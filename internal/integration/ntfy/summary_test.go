// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ntfy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"miniflux.app/v2/internal/model"
)

// fakeClock is a manually driven clock for deterministic window tests.
type fakeClock struct {
	t time.Time
}

func (c *fakeClock) Now() time.Time { return c.t }

func (c *fakeClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

// stubSummarySender records delivered summaries and fails the first
// failRemaining SendSummary calls with a simulated Ntfy outage.
type stubSummarySender struct {
	mu            sync.Mutex
	calls         int
	failRemaining int
	sent          []*Summary
}

func (s *stubSummarySender) SendSummary(_ context.Context, summary *Summary) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.calls++
	if s.failRemaining > 0 {
		s.failRemaining--
		return errors.New("ntfy stub: simulated HTTP 500")
	}
	s.sent = append(s.sent, summary)
	return nil
}

func (s *stubSummarySender) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *stubSummarySender) delivered() []*Summary {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Summary, len(s.sent))
	copy(out, s.sent)
	return out
}

func summaryTestEntry(id int64, title, rawURL string) *model.Entry {
	return &model.Entry{ID: id, Title: title, URL: rawURL}
}

func summaryTestFeed(id int64, title string) *model.Feed {
	return &model.Feed{ID: id, Title: title, NtfyEnabled: true}
}

// TestSummaryWindowAcceptance is the acceptance scenario required by the
// feature: a fake clock, two subscriptions, a duplicate fetch and a Ntfy
// sender stub that fails once. It verifies the notification count, the
// aggregated content (total + per-subscription links) and recovery through
// bounded retry, and that articles after the window end form the next summary.
func TestSummaryWindowAcceptance(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, time.December, 4, 10, 0, 0, 0, time.UTC)}
	stub := &stubSummarySender{failRemaining: 1} // one failure, then recovery

	agg := NewSummaryAggregator(42, stub, SummaryOptions{
		Window:      10 * time.Minute,
		Now:         clock.Now,
		MaxAttempts: 3,
		// Deterministic backoff: the first retry is scheduled one minute
		// after the first failed attempt.
		Backoff: func(failedAttempt int) time.Duration {
			return time.Duration(failedAttempt) * time.Minute
		},
	})

	feedA := summaryTestFeed(1, "Tech Daily")
	feedB := summaryTestFeed(2, "World News")

	feedAEntries := model.Entries{
		summaryTestEntry(101, "Go 1.27 released", "https://tech.example.com/go-1-27"),
		summaryTestEntry(102, "A new RSS reader", "https://tech.example.com/rss-reader"),
		summaryTestEntry(103, "Postgres 18 tips", "https://tech.example.com/pg18-tips"),
	}
	feedBEntries := model.Entries{
		summaryTestEntry(201, "City opens new library", "https://news.example.com/library"),
		summaryTestEntry(202, "Weather: cold weekend", "https://news.example.com/weather"),
	}

	// One refresh brings ten-plus articles across the two subscriptions
	// (here 3 + 2 in the focused scenario).
	if added := agg.Add(feedA, feedAEntries); added != 3 {
		t.Fatalf("first feed batch: added %d entries, want 3", added)
	}
	if added := agg.Add(feedB, feedBEntries); added != 2 {
		t.Fatalf("second feed batch: added %d entries, want 2", added)
	}
	if got := agg.OpenCount(); got != 5 {
		t.Fatalf("open window holds %d articles, want 5", got)
	}

	// A repeated fetch of the same feeds returns the same articles; they must
	// not be counted again.
	if added := agg.Add(feedA, feedAEntries); added != 0 {
		t.Fatalf("duplicate fetch of feed A added %d entries, want 0", added)
	}
	if added := agg.Add(feedB, feedBEntries); added != 0 {
		t.Fatalf("duplicate fetch of feed B added %d entries, want 0", added)
	}
	if got := agg.OpenCount(); got != 5 {
		t.Fatalf("after duplicate fetch open window holds %d articles, want 5", got)
	}

	// Before the window ends no notification may be sent.
	if err := agg.Tick(context.Background()); err != nil {
		t.Fatalf("Tick before window end returned unexpected error: %v", err)
	}
	if got := stub.callCount(); got != 0 {
		t.Fatalf("sender calls before window end = %d, want 0", got)
	}

	// Advance the fake clock to the window end and sweep. The stub fails its
	// first attempt: the summary must be retained, not lost.
	clock.Advance(10 * time.Minute) // 10:10, window [10:00, 10:10)
	if err := agg.Tick(context.Background()); err == nil {
		t.Fatal("expected the first Tick at window close to return the stub failure")
	}
	if got := stub.callCount(); got != 1 {
		t.Fatalf("sender calls after failed close = %d, want 1", got)
	}
	if got := agg.PendingCount(); got != 1 {
		t.Fatalf("pending summaries after failure = %d, want 1 (summary must be retained)", got)
	}
	if agg.DeliveredCount != 0 {
		t.Fatalf("delivered count after failure = %d, want 0", agg.DeliveredCount)
	}

	pending := agg.PendingSummaries()
	if len(pending) != 1 {
		t.Fatalf("PendingSummaries len = %d, want 1", len(pending))
	}
	retained := pending[0]
	if retained.Total() != 5 {
		t.Fatalf("retained summary total = %d, want 5 (duplicate fetch must not recount)", retained.Total())
	}
	if len(retained.Groups) != 2 {
		t.Fatalf("retained summary groups = %d, want 2 subscriptions", len(retained.Groups))
	}
	assertGroup(t, retained.Groups[0], 1, "Tech Daily", 3, 101, 102, 103)
	assertGroup(t, retained.Groups[1], 2, "World News", 2, 201, 202)
	if retained.Attempts() != 1 {
		t.Fatalf("retained summary attempts = %d, want 1", retained.Attempts())
	}
	assertSummaryContent(t, retained,
		[]string{
			"5", "2",
			"Tech Daily", "World News",
			"Go 1.27 released", "A new RSS reader", "Postgres 18 tips",
			"City opens new library", "Weather: cold weekend",
			"https://tech.example.com/go-1-27",
			"https://tech.example.com/rss-reader",
			"https://tech.example.com/pg18-tips",
			"https://news.example.com/library",
			"https://news.example.com/weather",
		},
	)

	// Advance past the retry backoff and sweep again: the one-shot failure is
	// consumed and the retained summary is delivered exactly once.
	clock.Advance(time.Minute) // 10:11, retry due at 10:11
	if err := agg.Tick(context.Background()); err != nil {
		t.Fatalf("retry Tick returned unexpected error: %v", err)
	}
	if got := stub.callCount(); got != 2 {
		t.Fatalf("sender calls after recovery = %d, want 2", got)
	}
	if got := agg.PendingCount(); got != 0 {
		t.Fatalf("pending summaries after recovery = %d, want 0", got)
	}
	if agg.DeliveredCount != 1 {
		t.Fatalf("delivered count = %d, want 1", agg.DeliveredCount)
	}
	delivered := stub.delivered()
	if len(delivered) != 1 {
		t.Fatalf("delivered notifications = %d, want exactly 1 for the first window", len(delivered))
	}
	if delivered[0] != retained {
		t.Fatal("recovered notification must be the same retained summary instance")
	}
	if delivered[0].Attempts() != 2 {
		t.Fatalf("delivered summary attempts = %d, want 2", delivered[0].Attempts())
	}
	assertSummaryContent(t, delivered[0], []string{"5", "Tech Daily", "World News", "https://news.example.com/weather"})

	// A new article arriving after the window ended opens the NEXT summary.
	newEntry := summaryTestEntry(104, "Fresh after window", "https://tech.example.com/after-window")
	if added := agg.Add(feedA, model.Entries{newEntry}); added != 1 {
		t.Fatalf("post-window batch added %d, want 1", added)
	}
	if delivered[0].Total() != 5 {
		t.Fatalf("first delivered summary mutated: total = %d, want 5", delivered[0].Total())
	}
	if got := agg.OpenCount(); got != 1 {
		t.Fatalf("new window open count = %d, want 1", got)
	}

	// Close the second window; the stub is healthy now, so one more
	// notification with only the post-window article is sent.
	clock.Advance(10 * time.Minute) // 10:21
	if err := agg.Tick(context.Background()); err != nil {
		t.Fatalf("second window Tick returned unexpected error: %v", err)
	}
	delivered = stub.delivered()
	if len(delivered) != 2 {
		t.Fatalf("total delivered notifications = %d, want 2 (one per window)", len(delivered))
	}
	second := delivered[1]
	if second.Total() != 1 || len(second.Groups) != 1 {
		t.Fatalf("second summary = %d articles in %d groups, want 1 article in 1 group", second.Total(), len(second.Groups))
	}
	assertGroup(t, second.Groups[0], 1, "Tech Daily", 1, 104)
	assertSummaryContent(t, second, []string{"1", "Tech Daily", "Fresh after window", "https://tech.example.com/after-window"})
	if strings.Contains(RenderMust(t, second, nil), "go-1-27") {
		t.Fatal("second summary must not contain articles from the closed first window")
	}

	// With nothing pending, further sweeps must not produce extra sends.
	if err := agg.Tick(context.Background()); err != nil {
		t.Fatalf("idle Tick returned unexpected error: %v", err)
	}
	if got := stub.callCount(); got != 3 {
		t.Fatalf("total sender calls = %d, want 3 (1 failed + 1 retry + second window)", got)
	}
}

// TestSummaryBoundedRetry verifies that a persistently failing sender keeps
// the summary pending across retries but gives up after MaxAttempts, so a
// broken Ntfy endpoint cannot retry forever.
func TestSummaryBoundedRetry(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, time.December, 4, 12, 0, 0, 0, time.UTC)}
	stub := &stubSummarySender{failRemaining: 100} // always fails
	agg := NewSummaryAggregator(9, stub, SummaryOptions{
		Window:      time.Minute,
		Now:         clock.Now,
		MaxAttempts: 3,
		Backoff:     func(failedAttempt int) time.Duration { return time.Duration(failedAttempt) * time.Minute },
	})

	feed := summaryTestFeed(1, "Solo Feed")
	agg.Add(feed, model.Entries{summaryTestEntry(1, "Only article", "https://example.com/one")})

	clock.Advance(time.Minute)
	if err := agg.Tick(context.Background()); err == nil {
		t.Fatal("expected failure from always-failing stub")
	}
	if stub.callCount() != 1 || agg.PendingCount() != 1 {
		t.Fatalf("after attempt 1: calls=%d pending=%d, want 1/1", stub.callCount(), agg.PendingCount())
	}

	clock.Advance(time.Minute)
	if err := agg.Tick(context.Background()); err == nil {
		t.Fatal("expected failure on retry 1")
	}
	if stub.callCount() != 2 || agg.PendingCount() != 1 {
		t.Fatalf("after attempt 2: calls=%d pending=%d, want 2/1", stub.callCount(), agg.PendingCount())
	}

	// Backoff after the second failed attempt is 2 minutes.
	clock.Advance(2 * time.Minute)
	if err := agg.Tick(context.Background()); err == nil {
		t.Fatal("expected failure on attempt 3")
	}
	if stub.callCount() != 3 {
		t.Fatalf("calls after final attempt = %d, want 3", stub.callCount())
	}
	if agg.PendingCount() != 0 {
		t.Fatalf("pending after exhausting retries = %d, want 0 (summary dropped)", agg.PendingCount())
	}
	if agg.DroppedCount != 1 {
		t.Fatalf("dropped count = %d, want 1", agg.DroppedCount)
	}

	// Advancing the clock and sweeping again must not resurrect the dropped
	// summary or issue more attempts.
	clock.Advance(time.Hour)
	if err := agg.Tick(context.Background()); err != nil {
		t.Fatalf("Tick after drop returned unexpected error: %v", err)
	}
	if stub.callCount() != 3 {
		t.Fatalf("calls after drop = %d, want 3 (bounded retry)", stub.callCount())
	}
}

// TestRenderSummaryLinkResolver verifies that the renderer uses resolved
// links (for example internal Miniflux URLs) and falls back to the article
// URL when the resolver returns an empty string.
func TestRenderSummaryLinkResolver(t *testing.T) {
	summary := &Summary{
		UserID: 1,
		Groups: []SummaryGroup{{
			FeedID:    1,
			FeedTitle: "Feed",
			Entries: []SummaryEntry{{
				FeedID: 1, FeedTitle: "Feed", EntryID: 77,
				Title: "Internal link article", URL: "https://example.com/article",
			}},
		}},
	}

	title, body := RenderSummary(summary, func(entry SummaryEntry) string {
		return fmt.Sprintf("https://miniflux.example/unread/entry/%d", entry.EntryID)
	})
	if !strings.Contains(title, "1 篇新文章") {
		t.Fatalf("title missing total count: %q", title)
	}
	if !strings.Contains(body, "https://miniflux.example/unread/entry/77") {
		t.Fatalf("body must contain resolved internal link:\n%s", body)
	}
	if strings.Contains(body, "(https://example.com/article)") {
		t.Fatalf("resolved link should replace the canonical URL in markdown destination:\n%s", body)
	}

	_, bodyFallback := RenderSummary(summary, func(SummaryEntry) string { return "" })
	if !strings.Contains(bodyFallback, "https://example.com/article") {
		t.Fatalf("empty resolver result must fall back to article URL:\n%s", bodyFallback)
	}

	_, bodyNil := RenderSummary(summary, nil)
	if !strings.Contains(bodyNil, "[Internal link article](https://example.com/article)") {
		t.Fatalf("nil resolver should render canonical markdown link:\n%s", bodyNil)
	}
}

// TestSummaryHubPerUserWindows verifies that the hub keeps independent
// per-user windows and applies each user's configured window length.
func TestSummaryHubPerUserWindows(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, time.December, 4, 8, 0, 0, 0, time.UTC)}
	stubs := map[int64]*stubSummarySender{}
	var stubsMu sync.Mutex
	factory := func(integrations *model.Integration, _ *model.Feed) SummarySender {
		stubsMu.Lock()
		defer stubsMu.Unlock()
		stub, ok := stubs[integrations.UserID]
		if !ok {
			stub = &stubSummarySender{}
			stubs[integrations.UserID] = stub
		}
		return stub
	}

	hub := NewSummaryHub(SummaryHubConfig{
		Now:                   clock.Now,
		DisableBackgroundLoop: true,
		Backoff:               func(int) time.Duration { return time.Minute },
		NewSender:             factory,
	})
	t.Cleanup(hub.Stop)

	userShort := &model.Integration{UserID: 1, NtfySummaryWindowMinutes: 10}
	userLong := &model.Integration{UserID: 2, NtfySummaryWindowMinutes: 0} // default 15m
	feed := summaryTestFeed(1, "Shared-looking Feed")

	hub.Add(userShort, feed, model.Entries{summaryTestEntry(1, "u1-a", "https://example.com/u1-a")})
	hub.Add(userShort, feed, model.Entries{summaryTestEntry(2, "u1-b", "https://example.com/u1-b")})
	hub.Add(userLong, feed, model.Entries{summaryTestEntry(3, "u2-a", "https://example.com/u2-a")})

	clock.Advance(10 * time.Minute)
	hub.TickAll(context.Background())

	stubsMu.Lock()
	stub1, ok1 := stubs[1]
	stub2, ok2 := stubs[2]
	stubsMu.Unlock()
	if !ok1 || stub1.callCount() != 1 || len(stub1.delivered()) != 1 {
		t.Fatalf("user 1 should have one delivered summary after 10m: ok=%v calls=%v", ok1, func() int {
			if ok1 {
				return stub1.callCount()
			}
			return -1
		}())
	}
	if stub1.delivered()[0].Total() != 2 {
		t.Fatalf("user 1 summary total = %d, want 2", stub1.delivered()[0].Total())
	}
	if ok2 && stub2.callCount() != 0 {
		t.Fatalf("user 2 window is 15m and must not flush at 10m, got %d calls", stub2.callCount())
	}

	clock.Advance(5 * time.Minute) // total 15m
	hub.TickAll(context.Background())
	if stub2.callCount() != 1 || len(stub2.delivered()) != 1 || stub2.delivered()[0].Total() != 1 {
		t.Fatalf("user 2 should flush its 15m window once with 1 article: calls=%d delivered=%d",
			stub2.callCount(), len(stub2.delivered()))
	}
}

func assertGroup(t *testing.T, group SummaryGroup, wantFeedID int64, wantTitle string, wantCount int, wantEntryIDs ...int64) {
	t.Helper()
	if group.FeedID != wantFeedID {
		t.Errorf("group feed ID = %d, want %d", group.FeedID, wantFeedID)
	}
	if group.FeedTitle != wantTitle {
		t.Errorf("group feed title = %q, want %q", group.FeedTitle, wantTitle)
	}
	if len(group.Entries) != wantCount {
		t.Fatalf("group %q has %d entries, want %d", wantTitle, len(group.Entries), wantCount)
	}
	if len(wantEntryIDs) != wantCount {
		t.Fatalf("test setup mismatch: %d wanted IDs for %d entries", len(wantEntryIDs), wantCount)
	}
	for i, wantID := range wantEntryIDs {
		if group.Entries[i].EntryID != wantID {
			t.Errorf("group %q entry %d ID = %d, want %d (title=%q)", wantTitle, i, group.Entries[i].EntryID, wantID, group.Entries[i].Title)
		}
	}
}

func assertSummaryContent(t *testing.T, summary *Summary, wantedSubstrings []string) {
	t.Helper()
	title, body := RenderSummary(summary, nil)
	rendered := title + "\n" + body
	for _, want := range wantedSubstrings {
		if !strings.Contains(rendered, want) {
			t.Errorf("summary notification missing expected content %q\n--- rendered title:\n%s\n--- body:\n%s", want, title, body)
		}
	}
}

func RenderMust(t *testing.T, summary *Summary, linkFor SummaryLinkResolver) string {
	t.Helper()
	title, body := RenderSummary(summary, linkFor)
	return title + "\n" + body
}
