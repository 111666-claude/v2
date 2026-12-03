// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	miniflux "miniflux.app/v2/client"
)

// mutableFeedFixture serves an RSS document whose single item keeps the same
// GUID while its body changes between versions, mirroring a publisher that
// edits an article in place.
type mutableFeedFixture struct {
	server  *httptest.Server
	feedURL string
	version int
}

func newMutableFeedFixture(t *testing.T) *mutableFeedFixture {
	t.Helper()

	fixture := &mutableFeedFixture{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /feed.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, fixture.document())
	})
	fixture.server = httptest.NewServer(mux)
	t.Cleanup(fixture.server.Close)
	fixture.feedURL = fixture.server.URL + "/feed.xml"
	return fixture
}

func (f *mutableFeedFixture) document() string {
	body := "Original article body."
	if f.version >= 2 {
		body = "Updated article body after the editorial fix."
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
<channel>
	<title>Mutable Feed</title>
	<link>%[1]s</link>
	<description>Feed whose item keeps the same GUID across edits</description>
	<item>
		<guid isPermaLink="false">stable-guid</guid>
		<title>Stable title</title>
		<link>%[1]sarticle</link>
		<pubDate>%[2]s</pubDate>
		<description>%[3]s</description>
	</item>
</channel>
</rss>
`, f.server.URL+"/", time.Date(2025, time.January, 1, 10, 0, 0, 0, time.UTC).Format(time.RFC1123Z), body)
}

// TestContentVersionEndToEndSameGUIDEdit drives the full HTTP path: subscribe,
// refresh, edit the upstream article behind the same GUID, refresh again and
// verify the content version clock behaves independently of user state.
func TestContentVersionEndToEndSameGUIDEdit(t *testing.T) {
	fixture := newMutableFeedFixture(t)
	client, _ := newRegularUser(t)

	feedID, err := client.CreateFeed(&miniflux.FeedCreationRequest{FeedURL: fixture.feedURL})
	if err != nil {
		t.Fatal(err)
	}

	result := listFeedEntries(t, client, feedID, &miniflux.Filter{Order: "id", Direction: "asc"})
	if len(result.Entries) != 1 {
		t.Fatalf("Expected one entry, got %d", len(result.Entries))
	}
	entryID := result.Entries[0].ID
	firstVersion := result.Entries[0].ContentChangedAt
	if firstVersion.IsZero() {
		t.Fatal("New entry is missing its content version timestamp")
	}

	// Repeated fetch of the unchanged upstream document must not bump either clock.
	if err := client.ForceRefreshFeed(feedID); err != nil {
		t.Fatal(err)
	}
	entry, err := client.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if !entry.ContentChangedAt.Equal(firstVersion) {
		t.Fatalf("No-op refresh moved the content version: %v -> %v", firstVersion, entry.ContentChangedAt)
	}

	// User state changes move changed_at but not the content version.
	beforeStateChange := time.Now().Add(-time.Second)
	if err := client.UpdateEntries([]int64{entryID}, miniflux.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	if err := client.UpdateEntriesStarred([]int64{entryID}, true); err != nil {
		t.Fatal(err)
	}
	entry, err = client.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if !entry.ContentChangedAt.Equal(firstVersion) {
		t.Fatalf("Read/starred state change moved the content version to %v", entry.ContentChangedAt)
	}
	if entry.ChangedAt.Before(beforeStateChange) {
		t.Fatalf("State change did not move changed_at: %v", entry.ChangedAt)
	}
	if entry.Status != miniflux.EntryStatusRead || !entry.Starred {
		t.Fatalf("Unexpected entry state: status=%q starred=%v", entry.Status, entry.Starred)
	}

	// The cursor carries the full nanosecond water mark so two content
	// versions produced within the same second stay distinguishable, plus
	// the ID tiebreak for rows sharing one exact version timestamp.
	sync := func(cursorNanos int64, afterEntryID int64) *miniflux.EntryResultSet {
		t.Helper()
		result, err := client.FeedEntries(feedID, &miniflux.Filter{
			Order: "content_changed_at", Direction: "asc", Limit: 100,
			ContentChangedAfterNanos:   cursorNanos,
			ContentChangedAfterEntryID: afterEntryID,
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if result := sync(firstVersion.UnixNano(), entryID); len(result.Entries) != 0 {
		t.Fatalf("Content cursor returned %d entries before any upstream edit", len(result.Entries))
	}

	// Publish an edit behind the same GUID and force the crawler to re-ingest it.
	fixture.version = 2
	beforeEdit := time.Now().Add(-time.Second)
	if err := client.ForceRefreshFeed(feedID); err != nil {
		t.Fatal(err)
	}
	entry, err = client.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if !entry.ContentChangedAt.After(firstVersion) {
		t.Fatalf("Upstream edit did not advance the content version: %v", entry.ContentChangedAt)
	}
	if entry.ContentChangedAt.Before(beforeEdit) {
		t.Fatalf("Content version %v predates the edit at %v", entry.ContentChangedAt, beforeEdit)
	}
	secondVersion := entry.ContentChangedAt

	// The incremental cursor now delivers exactly the edited entry, once.
	editedSync := sync(firstVersion.UnixNano(), entryID)
	if len(editedSync.Entries) != 1 || editedSync.Entries[0].ID != entryID {
		ids := make([]int64, len(editedSync.Entries))
		for i, e := range editedSync.Entries {
			ids[i] = e.ID
		}
		t.Fatalf("Incremental content sync returned %v, want only entry %d", ids, entryID)
	}

	// Advancing the cursor to the new water mark drains the feed again.
	if result := sync(secondVersion.UnixNano(), entryID); len(result.Entries) != 0 {
		t.Fatalf("Cursor at the latest water mark returned %d unexpected entries", len(result.Entries))
	}

	// Another no-op refresh keeps the second version.
	if err := client.ForceRefreshFeed(feedID); err != nil {
		t.Fatal(err)
	}
	entry, err = client.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if !entry.ContentChangedAt.Equal(secondVersion) {
		t.Fatalf("No-op refresh after edit moved the content version: %v -> %v", secondVersion, entry.ContentChangedAt)
	}
}
