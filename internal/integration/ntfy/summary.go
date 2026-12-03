// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ntfy // import "miniflux.app/v2/internal/integration/ntfy"

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"miniflux.app/v2/internal/model"
)

const (
	// DefaultSummaryWindow is the window length used when summary mode is
	// enabled but the user did not configure a positive window.
	DefaultSummaryWindow = 15 * time.Minute

	// MaxSummaryWindow caps the configured window at 24 hours.
	MaxSummaryWindow = 24 * time.Hour

	// DefaultSummaryMaxAttempts is the default upper bound on delivery
	// attempts for a pending summary (the first attempt plus retries).
	DefaultSummaryMaxAttempts = 3

	// DefaultSummaryBackoffBase is the base delay between retries; the
	// default backoff doubles it after every failed attempt.
	DefaultSummaryBackoffBase = 30 * time.Second

	// summarySweepInterval is how often the production hub checks for
	// windows that reached their end and for due retries.
	summarySweepInterval = time.Second
)

// SummarySender delivers one aggregated summary notification.
// *Client implements this interface. Tests may provide a stub to simulate
// delivery failures without any HTTP traffic.
type SummarySender interface {
	SendSummary(ctx context.Context, summary *Summary) error
}

// SummaryEntry is a single article carried by a summary.
type SummaryEntry struct {
	FeedID    int64
	FeedTitle string
	EntryID   int64
	Title     string
	// URL is the canonical article URL. The sender may replace it with an
	// internal Miniflux entry URL when internal links are enabled.
	URL string
}

// SummaryGroup collects the new articles of one subscription (feed) inside a
// summary window.
type SummaryGroup struct {
	FeedID    int64
	FeedTitle string
	Entries   []SummaryEntry
}

// Summary is the single notification produced for one closed summary window.
// It is grouped by subscription and carries the total article count.
type Summary struct {
	// ID uniquely identifies the window summary and stays stable across
	// retries.
	ID string
	// UserID is the owning user (the summary window is user-level).
	UserID int64
	// StartedAt is the time at which the window opened (first accepted item).
	StartedAt time.Time
	// EndedAt is the exclusive end of the window. Items arriving at or after
	// EndedAt belong to the next summary.
	EndedAt time.Time
	// Groups holds the window's articles grouped by subscription, in the
	// order in which the subscriptions first appeared.
	Groups []SummaryGroup
	// Priority is the highest per-feed Ntfy priority observed in the window
	// (zero means "use the client/server default").
	Priority int

	attempts    int
	nextRetryAt time.Time
	keys        map[string]struct{}
}

// Total returns the number of unique articles contained in the summary.
func (s *Summary) Total() int {
	total := 0
	for _, group := range s.Groups {
		total += len(group.Entries)
	}
	return total
}

// Attempts returns how many delivery attempts have been made so far.
func (s *Summary) Attempts() int {
	return s.attempts
}

// SummaryOptions configures a SummaryAggregator. The zero value is usable and
// picks production defaults; tests inject a fake clock and a deterministic
// backoff.
type SummaryOptions struct {
	// Window is the length of a summary window. Defaults to DefaultSummaryWindow.
	Window time.Duration
	// MaxAttempts bounds the total number of delivery attempts. Defaults to
	// DefaultSummaryMaxAttempts.
	MaxAttempts int
	// Backoff returns the delay before the retry following failedAttempt
	// (failedAttempt is 1-based). Defaults to exponential backoff.
	Backoff func(failedAttempt int) time.Duration
	// Now is the clock source. Defaults to time.Now.
	Now func() time.Time
}

// SummaryAggregator is the deterministic, per-user state machine behind the
// optional Ntfy summary window. It is safe for concurrent use: refresh
// goroutines call Add while a driver calls Tick.
//
// The aggregator never sends by itself: a driver (the SummaryHub background
// sweeper in production, or the test itself with a fake clock) calls Tick,
// which closes due windows and delivers due summaries through the Sender.
// A failed delivery keeps the summary pending and schedules a bounded retry.
type SummaryAggregator struct {
	mu          sync.Mutex
	userID      int64
	now         func() time.Time
	window      time.Duration
	maxAttempts int
	backoff     func(int) time.Duration
	sender      SummarySender

	// open is the currently accumulating window, or nil between windows.
	open *Summary
	// pending holds closed windows awaiting delivery or retry.
	pending []*Summary
	// seen contains dedup keys of every item held by the aggregator
	// (open window plus pending summaries).
	seen map[string]struct{}
	seq  int

	// Counters useful for observability and tests.
	DeliveredCount int
	DroppedCount   int
	SendAttempts   int
}

// NewSummaryAggregator creates an aggregator for one user.
func NewSummaryAggregator(userID int64, sender SummarySender, opts SummaryOptions) *SummaryAggregator {
	window := opts.Window
	if window <= 0 {
		window = DefaultSummaryWindow
	}
	maxAttempts := opts.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultSummaryMaxAttempts
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	backoff := opts.Backoff
	if backoff == nil {
		backoff = defaultSummaryBackoff
	}

	return &SummaryAggregator{
		userID:      userID,
		now:         now,
		window:      window,
		maxAttempts: maxAttempts,
		backoff:     backoff,
		sender:      sender,
		seen:        make(map[string]struct{}),
	}
}

func defaultSummaryBackoff(failedAttempt int) time.Duration {
	backoff := DefaultSummaryBackoffBase << (failedAttempt - 1)
	maxBackoff := 5 * time.Minute
	if backoff > maxBackoff || backoff <= 0 {
		return maxBackoff
	}
	return backoff
}

// SetSender replaces the delivery sender (used when the user's integration
// settings are reloaded between refresh batches).
func (a *SummaryAggregator) SetSender(sender SummarySender) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sender = sender
}

// SetWindow updates the window length used for newly opened windows. Already
// open windows keep their original end time.
func (a *SummaryAggregator) SetWindow(window time.Duration) {
	if window <= 0 {
		window = DefaultSummaryWindow
	}
	if window > MaxSummaryWindow {
		window = MaxSummaryWindow
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.window = window
}

// Add ingests a batch of newly fetched entries from one subscription refresh.
// Entries are deduplicated by (feed ID, entry ID) with the URL as fallback, so
// a repeated fetch of the same articles never counts twice. It returns the
// number of entries actually added to the open window.
//
// If the current window has already ended according to the clock, it is closed
// first and the batch starts the next window: articles arriving after the
// window end go into the following summary.
func (a *SummaryAggregator) Add(feed *model.Feed, entries model.Entries) int {
	a.mu.Lock()
	defer a.mu.Unlock()

	now := a.now()
	a.rollWindowLocked(now)

	added := 0
	for _, entry := range entries {
		if entry == nil {
			continue
		}

		feedID, feedTitle := resolveFeedIdentity(feed, entry)
		key := summaryEntryKey(feedID, entry)
		if _, duplicate := a.seen[key]; duplicate {
			continue
		}

		if a.open == nil {
			a.open = a.newWindowLocked(now)
		}

		group := a.findGroupLocked(a.open, feedID)
		if group == nil {
			a.open.Groups = append(a.open.Groups, SummaryGroup{
				FeedID:    feedID,
				FeedTitle: feedTitle,
			})
			group = &a.open.Groups[len(a.open.Groups)-1]
		}

		group.Entries = append(group.Entries, SummaryEntry{
			FeedID:    feedID,
			FeedTitle: feedTitle,
			EntryID:   entry.ID,
			Title:     entry.Title,
			URL:       entry.URL,
		})

		a.open.Priority = maxPriority(a.open.Priority, feedPriority(feed))
		a.open.keys[key] = struct{}{}
		a.seen[key] = struct{}{}
		added++
	}

	return added
}

// Tick advances the state machine at the current clock time: it closes windows
// whose end has been reached and attempts delivery of summaries whose retry
// time is due. A failed delivery leaves the summary pending with an
// incremented attempt count and a backoff; once MaxAttempts is reached the
// summary is dropped (bounded retry). Tick returns the last delivery error,
// if any, for logging.
func (a *SummaryAggregator) Tick(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	now := a.now()
	a.rollWindowLocked(now)

	var lastErr error
	for i := 0; i < len(a.pending); {
		summary := a.pending[i]
		if !summary.nextRetryAt.IsZero() && now.Before(summary.nextRetryAt) {
			i++
			continue
		}

		if a.sender == nil {
			err := fmt.Errorf("ntfy summary: no sender configured for user %d", a.userID)
			summary.attempts++
			lastErr = err
			if summary.attempts >= a.maxAttempts {
				a.pending = append(a.pending[:i], a.pending[i+1:]...)
				a.forgetKeysLocked(summary)
				a.DroppedCount++
				continue
			}
			summary.nextRetryAt = now.Add(a.backoff(summary.attempts))
			i++
			continue
		}

		summary.attempts++
		a.SendAttempts++
		err := a.sender.SendSummary(ctx, summary)
		if err == nil {
			a.pending = append(a.pending[:i], a.pending[i+1:]...)
			a.forgetKeysLocked(summary)
			a.DeliveredCount++
			slog.Debug("Ntfy summary notification delivered",
				slog.Int64("user_id", a.userID),
				slog.String("summary_id", summary.ID),
				slog.Int("articles", summary.Total()),
				slog.Int("subscriptions", len(summary.Groups)),
				slog.Int("attempts", summary.attempts),
			)
			continue
		}

		lastErr = err
		slog.Warn("Unable to send Ntfy summary; retaining pending summary for bounded retry",
			slog.Int64("user_id", a.userID),
			slog.String("summary_id", summary.ID),
			slog.Int("articles", summary.Total()),
			slog.Int("attempt", summary.attempts),
			slog.Int("max_attempts", a.maxAttempts),
			slog.Any("error", err),
		)

		if summary.attempts >= a.maxAttempts {
			slog.Error("Ntfy summary dropped after exhausting bounded retries",
				slog.Int64("user_id", a.userID),
				slog.String("summary_id", summary.ID),
				slog.Int("articles", summary.Total()),
				slog.Int("attempts", summary.attempts),
				slog.Any("error", err),
			)
			a.pending = append(a.pending[:i], a.pending[i+1:]...)
			a.forgetKeysLocked(summary)
			a.DroppedCount++
			continue
		}

		summary.nextRetryAt = a.now().Add(a.backoff(summary.attempts))
		i++
	}

	return lastErr
}

// PendingCount returns the number of closed summaries waiting for delivery or
// retry.
func (a *SummaryAggregator) PendingCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.pending)
}

// OpenCount returns the number of articles currently accumulated in the open
// window (zero when no window is open).
func (a *SummaryAggregator) OpenCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.open == nil {
		return 0
	}
	return a.open.Total()
}

// PendingSummaries returns a copy of the pending summaries (for tests and
// diagnostics). The returned summaries must not be mutated.
func (a *SummaryAggregator) PendingSummaries() []*Summary {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]*Summary, len(a.pending))
	copy(out, a.pending)
	return out
}

func (a *SummaryAggregator) rollWindowLocked(now time.Time) {
	if a.open != nil && !now.Before(a.open.EndedAt) {
		a.pending = append(a.pending, a.open)
		a.open = nil
	}
}

func (a *SummaryAggregator) newWindowLocked(now time.Time) *Summary {
	a.seq++
	return &Summary{
		ID:        fmt.Sprintf("user-%d-window-%d-%d", a.userID, now.UnixNano(), a.seq),
		UserID:    a.userID,
		StartedAt: now,
		EndedAt:   now.Add(a.window),
		keys:      make(map[string]struct{}),
	}
}

func (a *SummaryAggregator) findGroupLocked(summary *Summary, feedID int64) *SummaryGroup {
	for i := range summary.Groups {
		if summary.Groups[i].FeedID == feedID {
			return &summary.Groups[i]
		}
	}
	return nil
}

func (a *SummaryAggregator) forgetKeysLocked(summary *Summary) {
	for key := range summary.keys {
		delete(a.seen, key)
	}
}

func resolveFeedIdentity(feed *model.Feed, entry *model.Entry) (int64, string) {
	feedID := entry.FeedID
	feedTitle := ""
	if feed != nil {
		if feed.ID != 0 {
			feedID = feed.ID
		}
		feedTitle = feed.Title
	}
	if entry.Feed != nil {
		if entry.Feed.ID != 0 {
			feedID = entry.Feed.ID
		}
		if feedTitle == "" {
			feedTitle = entry.Feed.Title
		}
	}
	if feedTitle == "" {
		feedTitle = fmt.Sprintf("subscription-%d", feedID)
	}
	return feedID, feedTitle
}

func feedPriority(feed *model.Feed) int {
	if feed == nil {
		return 0
	}
	return feed.NtfyPriority
}

func maxPriority(a, b int) int {
	if b > a {
		return b
	}
	return a
}

// summaryEntryKey identifies an article for dedup. Entry IDs are stable once
// the entries have been persisted; the URL is the fallback for entries
// without an ID (for example in unit tests).
func summaryEntryKey(feedID int64, entry *model.Entry) string {
	if entry.ID != 0 {
		return fmt.Sprintf("feed:%d:entry:%d", feedID, entry.ID)
	}
	return "url:" + entry.URL
}

// SummaryLinkResolver returns the openable link for a summary entry.
type SummaryLinkResolver func(entry SummaryEntry) string

// RenderSummary builds the Ntfy notification title and Markdown body for a
// summary. linkFor may be nil, in which case the canonical article URLs are
// used. The body states the total article count and lists every article grouped
// by subscription with its openable reading link.
func RenderSummary(summary *Summary, linkFor SummaryLinkResolver) (title string, body string) {
	total := summary.Total()
	subscriptions := len(summary.Groups)

	title = fmt.Sprintf("📰 %d 篇新文章 · %d 个订阅", total, subscriptions)

	var builder strings.Builder
	fmt.Fprintf(&builder, "本次摘要共 **%d** 篇新文章，来自 **%d** 个订阅：\n\n", total, subscriptions)

	for groupIndex, group := range summary.Groups {
		fmt.Fprintf(&builder, "**%s**（%d 篇）\n", sanitizeMarkdownText(group.FeedTitle), len(group.Entries))
		for i, entry := range group.Entries {
			link := entry.URL
			if linkFor != nil {
				if resolved := linkFor(entry); resolved != "" {
					link = resolved
				}
			}
			label := sanitizeMarkdownText(entry.Title)
			if label == "" {
				label = link
			}
			fmt.Fprintf(&builder, "%d. [%s](%s)\n", i+1, label, link)
		}
		if groupIndex < len(summary.Groups)-1 {
			builder.WriteString("\n")
		}
	}

	return title, strings.TrimRight(builder.String(), "\n")
}

// sanitizeMarkdownText removes characters that would break Markdown link
// labels or collapse the layout.
func sanitizeMarkdownText(value string) string {
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	value = strings.ReplaceAll(value, "[", "【")
	value = strings.ReplaceAll(value, "]", "】")
	return strings.TrimSpace(value)
}

// SummarySenderFactory builds the sender for a user from their integration
// settings and the feed currently being refreshed.
type SummarySenderFactory func(userIntegrations *model.Integration, feed *model.Feed) SummarySender

// SummaryHub keeps one SummaryAggregator per user and drives their windows.
// The production hub runs a background sweep; tests construct a hub with a
// fake clock and call TickAll directly.
type SummaryHub struct {
	mu          sync.Mutex
	now         func() time.Time
	window      time.Duration
	maxAttempts int
	backoff     func(int) time.Duration
	sweepEvery  time.Duration
	newSender   SummarySenderFactory
	disableLoop bool
	users       map[int64]*SummaryAggregator
	stopCh      chan struct{}
	startOnce   sync.Once
	stopOnce    sync.Once
}

// SummaryHubConfig configures a SummaryHub.
type SummaryHubConfig struct {
	Now                   func() time.Time
	Window                time.Duration
	MaxAttempts           int
	Backoff               func(failedAttempt int) time.Duration
	SweepEvery            time.Duration
	NewSender             SummarySenderFactory
	DisableBackgroundLoop bool
}

// NewSummaryHub creates a hub with production defaults unless overridden.
func NewSummaryHub(config SummaryHubConfig) *SummaryHub {
	now := config.Now
	if now == nil {
		now = time.Now
	}
	window := config.Window
	if window <= 0 {
		window = DefaultSummaryWindow
	}
	maxAttempts := config.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultSummaryMaxAttempts
	}
	backoff := config.Backoff
	if backoff == nil {
		backoff = defaultSummaryBackoff
	}
	sweepEvery := config.SweepEvery
	if sweepEvery <= 0 {
		sweepEvery = summarySweepInterval
	}
	newSender := config.NewSender
	if newSender == nil {
		newSender = defaultNtfySummarySender
	}

	return &SummaryHub{
		now:         now,
		window:      window,
		maxAttempts: maxAttempts,
		backoff:     backoff,
		sweepEvery:  sweepEvery,
		newSender:   newSender,
		disableLoop: config.DisableBackgroundLoop,
		users:       make(map[int64]*SummaryAggregator),
		stopCh:      make(chan struct{}),
	}
}

// defaultNtfySummarySender builds the real Ntfy client for a user-level
// summary. The summary is a single cross-subscription notification, so it uses
// the user-level Ntfy endpoint/topic/credentials; a feed-level topic override
// only applies to the legacy per-entry path.
func defaultNtfySummarySender(userIntegrations *model.Integration, feed *model.Feed) SummarySender {
	topic := userIntegrations.NtfyTopic
	if topic == "" && feed != nil {
		topic = feed.NtfyTopic
	}
	return NewClient(
		userIntegrations.NtfyURL,
		topic,
		userIntegrations.NtfyAPIToken,
		userIntegrations.NtfyUsername,
		userIntegrations.NtfyPassword,
		userIntegrations.NtfyIconURL,
		userIntegrations.NtfyInternalLinks,
		0,
	)
}

// Add routes a refresh batch into the owning user's summary window.
func (h *SummaryHub) Add(userIntegrations *model.Integration, feed *model.Feed, entries model.Entries) {
	if userIntegrations == nil || len(entries) == 0 {
		return
	}

	h.mu.Lock()
	aggregator, found := h.users[userIntegrations.UserID]
	if !found {
		aggregator = NewSummaryAggregator(userIntegrations.UserID, h.newSender(userIntegrations, feed), SummaryOptions{
			Window:      h.window,
			MaxAttempts: h.maxAttempts,
			Backoff:     h.backoff,
			Now:         h.now,
		})
		h.users[userIntegrations.UserID] = aggregator
	}
	aggregator.SetWindow(SummaryWindowForIntegration(userIntegrations, h.window))
	aggregator.SetSender(h.newSender(userIntegrations, feed))
	h.mu.Unlock()

	aggregator.Add(feed, entries)

	if !h.disableLoop {
		h.startBackgroundLoop()
	}
}

// TickAll advances every user aggregator and logs delivery errors. It is also
// the deterministic driver used by tests with a fake clock.
func (h *SummaryHub) TickAll(ctx context.Context) {
	h.mu.Lock()
	aggregators := make([]*SummaryAggregator, 0, len(h.users))
	for _, aggregator := range h.users {
		aggregators = append(aggregators, aggregator)
	}
	h.mu.Unlock()

	for _, aggregator := range aggregators {
		if err := aggregator.Tick(ctx); err != nil {
			slog.Warn("Ntfy summary sweep reported a delivery failure",
				slog.Int64("user_id", aggregator.userID),
				slog.Any("error", err),
			)
		}
	}
}

// PendingCount returns the number of pending summaries for one user.
func (h *SummaryHub) PendingCount(userID int64) int {
	h.mu.Lock()
	aggregator, found := h.users[userID]
	h.mu.Unlock()
	if !found {
		return 0
	}
	return aggregator.PendingCount()
}

// Stop terminates the background sweep loop. It is safe to call once; the
// process-wide default hub is never stopped.
func (h *SummaryHub) Stop() {
	h.stopOnce.Do(func() {
		close(h.stopCh)
	})
}

func (h *SummaryHub) startBackgroundLoop() {
	h.startOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(h.sweepEvery)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					h.TickAll(context.Background())
				case <-h.stopCh:
					return
				}
			}
		}()
	})
}

// SummaryWindowForIntegration resolves the configured user-level window. The
// setting is stored in whole minutes; zero/negative values fall back to the
// default and values above MaxSummaryWindow are clamped.
func SummaryWindowForIntegration(userIntegrations *model.Integration, fallback time.Duration) time.Duration {
	if userIntegrations == nil || userIntegrations.NtfySummaryWindowMinutes <= 0 {
		if fallback > 0 {
			return fallback
		}
		return DefaultSummaryWindow
	}
	window := time.Duration(userIntegrations.NtfySummaryWindowMinutes) * time.Minute
	if window > MaxSummaryWindow {
		return MaxSummaryWindow
	}
	return window
}

// defaultSummaryHub is the process-wide registry used by the integration
// layer during feed refreshes.
var defaultSummaryHub = NewSummaryHub(SummaryHubConfig{})

// DefaultSummaryHub returns the process-wide summary hub.
func DefaultSummaryHub() *SummaryHub {
	return defaultSummaryHub
}

// SetDefaultSummaryHub replaces the process-wide hub. It is intended for
// tests that drive a fake-clock hub; pass the previous hub returned by
// DefaultSummaryHub to restore.
func SetDefaultSummaryHub(hub *SummaryHub) {
	defaultSummaryHub = hub
}

// AddUserSummaryEntries routes newly fetched entries into the user's Ntfy
// summary window. Called by integration.PushEntries when the user has enabled
// summary mode.
func AddUserSummaryEntries(userIntegrations *model.Integration, feed *model.Feed, entries model.Entries) {
	defaultSummaryHub.Add(userIntegrations, feed, entries)
}
