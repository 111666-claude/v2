// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	miniflux "miniflux.app/v2/client"
	"miniflux.app/v2/internal/http/server/servertest"
	feedHandler "miniflux.app/v2/internal/reader/handler"
	"miniflux.app/v2/internal/reader/sharedfetch"
)

// countingFeedFixture serves an RSS feed whose entries can be filtered by
// title and counts how many times the feed endpoint was fetched.
type countingFeedFixture struct {
	server       *httptest.Server
	FeedURL      string
	requestCount atomic.Int64
	baseTitles   []string
	extraTitles  []string
}

func newCountingFeedFixture(t *testing.T) *countingFeedFixture {
	t.Helper()

	fixture := &countingFeedFixture{
		// Initial content: long replays and short clips.
		baseTitles: []string{
			"Long replay: keynote part 1",
			"Long replay: keynote part 2",
			"Short clip: best moment",
			"Short clip: behind the scenes",
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /feed.xml", func(w http.ResponseWriter, r *http.Request) {
		fixture.requestCount.Add(1)
		w.Header().Set("Content-Type", "application/rss+xml")
		// Expires: 0 makes the fetcher ignore ETag/Last-Modified caching, so
		// every refresh reaches the fixture and increments the counter.
		w.Header().Set("Expires", "0")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, fixture.feedDocument())
	})
	fixture.server = httptest.NewServer(mux)
	fixture.FeedURL = fixture.server.URL + "/feed.xml"
	t.Cleanup(fixture.server.Close)

	return fixture
}

// feedDocument renders the base entries plus any extra entries added later,
// simulating new videos published on the same channel.
func (f *countingFeedFixture) feedDocument() string {
	var feed strings.Builder
	feed.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
<channel>
	<title>Video Channel</title>
	<link>` + f.server.URL + `/</link>
	<description>Channel with replays and clips</description>`)

	allTitles := append(append([]string{}, f.baseTitles...), f.extraTitles...)
	for index, title := range allTitles {
		fmt.Fprintf(&feed, `
	<item>
		<guid isPermaLink="false">video-%[1]d</guid>
		<title>%[2]s</title>
		<link>%[3]s/videos/%[1]d</link>
		<pubDate>Wed, 01 Jan 2025 0%[1]d:00:00 GMT</pubDate>
		<description>Description of %[2]s</description>
	</item>`, index+1, title, f.server.URL)
	}
	feed.WriteString("\n</channel>\n</rss>\n")
	return feed.String()
}

func feedEntryCount(t *testing.T, client *miniflux.Client, feedID int64) int {
	t.Helper()
	result, err := client.FeedEntries(feedID, nil)
	if err != nil {
		t.Fatal(err)
	}
	return result.Total
}

// TestDuplicateFeedIsRejectedByOrdinaryCreation verifies that the classic
// duplicate guard still applies: only an explicit duplication may reuse a URL.
func TestDuplicateFeedIsRejectedByOrdinaryCreation(t *testing.T) {
	t.Parallel()

	testConfig := requireIntegrationTestConfig(t)
	fixture := servertest.NewFeedFixture(t)

	client, _ := testConfig.newRegularUser(t)
	feedID := fixture.Subscribe(t, client)
	if feedID == 0 {
		t.Fatal("Expected a valid source feed ID")
	}

	if _, err := client.CreateFeed(&miniflux.FeedCreationRequest{FeedURL: fixture.FeedURL}); !errors.Is(err, miniflux.ErrBadRequest) {
		t.Fatalf(`Ordinary duplicate creation must be rejected, got %v`, err)
	}
}

// TestExplicitFeedDuplicationWithTwoCategories is the acceptance test for the
// feature: one upstream URL backs two independent subscriptions living in two
// fixed categories, each with its own filter rules, read state, unread
// counters and refresh behavior, while the upstream is fetched only once per
// refresh wave.
func TestExplicitFeedDuplicationWithTwoCategories(t *testing.T) {
	t.Parallel()

	// Use a TTL long enough that two sequential refreshes always fall inside
	// one window (even under test-suite load), but short enough to wait out
	// for the second-wave expiry without a multi-second sleep. The per-cache
	// setter keeps parallel tests isolated from each other.
	const testTTL = 2 * time.Second
	feedHandler.SetSharedFeedFetchTTLForTest(testTTL)
	t.Cleanup(func() { feedHandler.SetSharedFeedFetchTTLForTest(sharedfetch.SnapshotTTLForTest()) })

	testConfig := requireIntegrationTestConfig(t)
	fixture := newCountingFeedFixture(t)

	client, _ := testConfig.newRegularUser(t)
	// Two fixed categories, one per subscription.
	replayCategory, err := client.CreateCategory("Replays")
	if err != nil {
		t.Fatal(err)
	}
	clipCategory, err := client.CreateCategory("Clips")
	if err != nil {
		t.Fatal(err)
	}

	// The original subscription stores the whole channel.
	sourceFeedID, err := client.CreateFeed(&miniflux.FeedCreationRequest{
		FeedURL:    fixture.FeedURL,
		CategoryID: replayCategory.ID,
	})
	if err != nil {
		t.Fatal(err)
	}

	initialEntries := feedEntryCount(t, client, sourceFeedID)
	if initialEntries != len(fixture.baseTitles) {
		t.Fatalf(`Expected the source feed to contain %d entries, got %d`, len(fixture.baseTitles), initialEntries)
	}

	// Explicit duplication into the second category.
	duplicateFeedID, err := client.DuplicateFeed(sourceFeedID, &miniflux.FeedDuplicationRequest{
		CategoryID: clipCategory.ID,
		Title:      "Video channel (clips)",
	})
	if err != nil {
		t.Fatal(err)
	}
	if duplicateFeedID == sourceFeedID || duplicateFeedID == 0 {
		t.Fatalf(`Expected a distinct new feed ID, got %d vs source %d`, duplicateFeedID, sourceFeedID)
	}

	// Both feeds point at the same upstream URL but live in their categories.
	sourceFeed, err := client.Feed(sourceFeedID)
	if err != nil {
		t.Fatal(err)
	}
	duplicateFeed, err := client.Feed(duplicateFeedID)
	if err != nil {
		t.Fatal(err)
	}
	if sourceFeed.FeedURL != duplicateFeed.FeedURL {
		t.Fatalf(`Both feeds must share the URL, got %q and %q`, sourceFeed.FeedURL, duplicateFeed.FeedURL)
	}
	if duplicateFeed.Category.ID != clipCategory.ID {
		t.Fatalf(`Duplicate must be in the clips category, got category %d`, duplicateFeed.Category.ID)
	}
	if sourceFeed.Category.ID != replayCategory.ID {
		t.Fatalf(`Source must stay in the replays category, got category %d`, sourceFeed.Category.ID)
	}

	// The duplicate starts with its own independent copy of the entries.
	if got := feedEntryCount(t, client, duplicateFeedID); got != initialEntries {
		t.Fatalf(`Expected the duplicate to start with %d entries, got %d`, initialEntries, got)
	}

	// Diverge the filter rules before new content arrives: the replay feed
	// keeps only "Long replay" entries while the clip feed keeps only
	// "Short clip" entries.
	if _, err := client.UpdateFeed(sourceFeedID, &miniflux.FeedModificationRequest{
		KeepFilterEntryRules: ptr(`EntryTitle=^Long replay`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.UpdateFeed(duplicateFeedID, &miniflux.FeedModificationRequest{
		KeepFilterEntryRules: ptr(`EntryTitle=^Short clip`),
	}); err != nil {
		t.Fatal(err)
	}

	// The channel publishes two new videos: one replay and one clip.
	fixture.extraTitles = []string{
		"Long replay: live finale",
		"Short clip: finale highlight",
	}

	// Force refresh both feeds. The shared fetch cache must collapse the two
	// refreshes into a single upstream request, while each feed applies its
	// own rules to the shared response.
	fixture.requestCount.Store(0)
	if err := client.ForceRefreshFeed(sourceFeedID); err != nil {
		t.Fatal(err)
	}
	if err := client.ForceRefreshFeed(duplicateFeedID); err != nil {
		t.Fatal(err)
	}

	if count := fixture.requestCount.Load(); count != 1 {
		t.Fatalf(`Expected exactly one upstream fetch for the shared refresh, got %d`, count)
	}

	// Each subscription ingests only the new entry matching its own rules:
	// the new replay is blocked on the clip feed and vice versa.
	replayEntries := feedEntryCount(t, client, sourceFeedID)
	clipEntries := feedEntryCount(t, client, duplicateFeedID)
	if replayEntries != initialEntries+1 {
		t.Fatalf(`Expected the replay feed to keep %d entries after filtering, got %d`, initialEntries+1, replayEntries)
	}
	if clipEntries != initialEntries+1 {
		t.Fatalf(`Expected the clip feed to keep %d entries after filtering, got %d`, initialEntries+1, clipEntries)
	}

	// A later refresh wave, once the shared snapshot TTL has elapsed, performs
	// a new fetch for both feeds and still collapses the pair into one request.
	fixture.extraTitles = append(fixture.extraTitles,
		"Long replay: encore stream",
		"Short clip: encore teaser",
	)
	// Wait beyond the per-cache snapshot TTL (testTTL, set above) so the next
	// wave refetches instead of reusing the previous snapshot.
	time.Sleep(testTTL + 200*time.Millisecond)
	fixture.requestCount.Store(0)
	if err := client.ForceRefreshFeed(sourceFeedID); err != nil {
		t.Fatal(err)
	}
	if err := client.ForceRefreshFeed(duplicateFeedID); err != nil {
		t.Fatal(err)
	}
	if count := fixture.requestCount.Load(); count != 1 {
		t.Fatalf(`Expected one upstream fetch per refresh wave, got %d`, count)
	}
	if got := feedEntryCount(t, client, sourceFeedID); got != replayEntries+1 {
		t.Fatalf(`Expected the replay feed to gain one entry, got %d (was %d)`, got, replayEntries)
	}
	if got := feedEntryCount(t, client, duplicateFeedID); got != clipEntries+1 {
		t.Fatalf(`Expected the clip feed to gain one entry, got %d (was %d)`, got, clipEntries)
	}
	clipEntries++

	// Read states stay independent: mark every replay entry as read and
	// verify the clip feed's unread counters are untouched.
	replayResult, err := client.FeedEntries(sourceFeedID, nil)
	if err != nil {
		t.Fatal(err)
	}
	replayIDs := make([]int64, 0, len(replayResult.Entries))
	for _, entry := range replayResult.Entries {
		replayIDs = append(replayIDs, entry.ID)
	}
	if err := client.UpdateEntries(replayIDs, miniflux.EntryStatusRead); err != nil {
		t.Fatal(err)
	}

	counters, err := client.FetchCounters()
	if err != nil {
		t.Fatal(err)
	}
	if unread := counters.UnreadCounters[sourceFeedID]; unread != 0 {
		t.Fatalf(`Expected no unread entries on the source feed, got %d`, unread)
	}
	if unread := counters.UnreadCounters[duplicateFeedID]; unread != clipEntries {
		t.Fatalf(`The duplicate must keep its own unread count %d, got %d`, clipEntries, unread)
	}

	// Changing the rules of one feed must not affect the other.
	if _, err := client.UpdateFeed(duplicateFeedID, &miniflux.FeedModificationRequest{
		KeepFilterEntryRules: ptr(`EntryTitle=^Long replay`),
	}); err != nil {
		t.Fatal(err)
	}
	sourceFeed, err = client.Feed(sourceFeedID)
	if err != nil {
		t.Fatal(err)
	}
	if sourceFeed.KeepFilterEntryRules != `EntryTitle=^Long replay` {
		t.Fatalf(`Source feed rules must be unchanged, got %q`, sourceFeed.KeepFilterEntryRules)
	}

	// Deleting one subscription must not affect the other.
	if err := client.DeleteFeed(sourceFeedID); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Feed(sourceFeedID); !errors.Is(err, miniflux.ErrNotFound) {
		t.Fatalf(`Source feed should be gone, got %v`, err)
	}
	if _, err := client.Feed(duplicateFeedID); err != nil {
		t.Fatalf(`Duplicate feed must survive the source feed deletion, got %v`, err)
	}
	if got := feedEntryCount(t, client, duplicateFeedID); got != clipEntries {
		t.Fatalf(`Duplicate entries must survive the source feed deletion, got %d entries`, got)
	}
}

func ptr(value string) *string {
	return &value
}
