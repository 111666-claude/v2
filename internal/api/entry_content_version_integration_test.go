// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// contentVersionTimestamps are fixed instants shared by the API tests.
var contentVersionTimestamps = []time.Time{
	time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC),
	time.Date(2026, time.February, 2, 0, 0, 0, 0, time.UTC),
	time.Date(2026, time.February, 3, 0, 0, 0, 0, time.UTC),
}

// newContentVersionQueryAPI reuses the shared temp-table fixture but gives
// every row an explicit content version and status history so that the
// content clock can be told apart from changed_at.
func newContentVersionQueryAPI(t *testing.T) (http.Handler, *sql.DB) {
	t.Helper()

	api, db := newEntryQueryAPI(t)

	// Rows 1-4 belong to user 1, row 7 to user 2. content_changed_at only
	// moves on content edits, while changed_at also moves when the user marks
	// an entry read or stars it.
	_, err := db.Exec(`
		DELETE FROM entries;
		INSERT INTO entries (id, user_id, feed_id, hash, title, url, author, content, status, starred,
			published_at, created_at, changed_at, content_changed_at, document_vectors, tags) VALUES
			(1, 1, 11, '1', 'Entry one',   'https://example.org/1', '', 'body one',   'unread', false,
				'2026-01-01 UTC', '2026-01-01 UTC', '2026-02-01 UTC', '2026-02-01 UTC', to_tsvector('one'),   ARRAY['tag']),
			(2, 1, 11, '2', 'Entry two',   'https://example.org/2', '', 'body two',   'read',   true,
				'2026-01-01 UTC', '2026-01-01 UTC', '2026-02-04 UTC', '2026-02-01 UTC', to_tsvector('two'),   ARRAY['tag']),
			(3, 1, 12, '3', 'Entry three', 'https://example.org/3', '', 'body three', 'unread', false,
				'2026-01-01 UTC', '2026-01-01 UTC', '2026-02-02 UTC', '2026-02-02 UTC', to_tsvector('three'), ARRAY['tag']),
			(4, 1, 11, '4', 'Entry four',  'https://example.org/4', '', 'body four',  'read',   false,
				'2026-01-01 UTC', '2026-01-01 UTC', '2026-02-05 UTC', '2026-02-02 UTC', to_tsvector('four'),  ARRAY['tag']),
			(7, 2, 16, '7', 'Other user',  'https://example.org/7', '', 'body seven', 'unread', false,
				'2026-01-01 UTC', '2026-01-01 UTC', '2026-02-02 UTC', '2026-02-02 UTC', to_tsvector('seven'), ARRAY['tag']);
	`)
	if err != nil {
		t.Fatal(err)
	}

	return api, db
}

// TestEntryContentChangedFiltersExercises the content version filters over
// HTTP and proves they follow content_changed_at rather than changed_at.
func TestEntryContentChangedFilters(t *testing.T) {
	api, _ := newContentVersionQueryAPI(t)

	feb1 := contentVersionTimestamps[0].Unix()
	feb2 := contentVersionTimestamps[1].Unix()
	feb3 := contentVersionTimestamps[2].Unix()

	for _, test := range []struct {
		name  string
		query string
		want  []int64
	}{
		// Rows 2 and 4 carry changed_at on Feb 4/5 (state changes), but their
		// content version stays on Feb 1/2. A content_after=Feb1 cursor must
		// exclude them from the first bucket instead of surfacing the state
		// change the way changed_after would.
		{"after first version", "content_changed_after=" + strconv.FormatInt(feb1, 10), []int64{3, 4}},
		{"before second version", "content_changed_before=" + strconv.FormatInt(feb2, 10), []int64{1, 2}},
		{"between versions", "content_changed_after=" + strconv.FormatInt(feb1, 10) +
			"&content_changed_before=" + strconv.FormatInt(feb3, 10), []int64{3, 4}},
		{"zero stays inactive", "content_changed_after=0&content_changed_before=0", []int64{1, 2, 3, 4}},
		// The state-only changed_at of rows 2/4 (Feb 4/5) is invisible to the
		// content filters: nothing matches after Feb 2.
		{"after last version", "content_changed_after=" + strconv.FormatInt(feb2, 10), nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			recorder := entryQueryAPIRequest(api, http.MethodGet, "/v1/entries?order=id&direction=asc&"+test.query, "")
			if recorder.Code != http.StatusOK {
				t.Fatalf("Got status %d: %s", recorder.Code, recorder.Body.String())
			}
			var result entriesResponse
			if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			got := make([]int64, len(result.Entries))
			for i, entry := range result.Entries {
				got[i] = entry.ID
			}
			if !slices.Equal(got, test.want) {
				t.Fatalf("Got %v, want %v", got, test.want)
			}
		})
	}

	// The entry is serialized with its independent content version.
	recorder := entryQueryAPIRequest(api, http.MethodGet, "/v1/entries?order=id&direction=asc&limit=1", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("Got status %d: %s", recorder.Code, recorder.Body.String())
	}
	var result entriesResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Entries) != 1 {
		t.Fatalf("Expected one entry, got %d", len(result.Entries))
	}
	if !result.Entries[0].ContentChangedAt.Equal(contentVersionTimestamps[0]) {
		t.Fatalf("Serialized content_changed_at = %v, want %v",
			result.Entries[0].ContentChangedAt, contentVersionTimestamps[0])
	}
}

// TestEntryContentChangedOrdering allows sorting by the content version
// column on both entry endpoints.
func TestEntryContentChangedOrdering(t *testing.T) {
	api, _ := newContentVersionQueryAPI(t)

	values := url.Values{"order": {"content_changed_at"}, "direction": {"asc"}, "limit": {"100"}}
	recorder := entryQueryAPIRequest(api, http.MethodGet, "/v1/entries?"+values.Encode(), "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("GetEntries got status %d: %s", recorder.Code, recorder.Body.String())
	}
	var entries entriesResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &entries); err != nil {
		t.Fatal(err)
	}
	want := []int64{1, 2, 3, 4}
	got := make([]int64, len(entries.Entries))
	for i, entry := range entries.Entries {
		got[i] = entry.ID
	}
	if !slices.Equal(got, want) {
		t.Fatalf("content_changed_at ordering got %v, want %v", got, want)
	}

	// The same ordering must work on the ID-only endpoint.
	recorder = entryQueryAPIRequest(api, http.MethodGet, "/v1/entries/ids?"+values.Encode(), "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("GetEntryIDs got status %d: %s", recorder.Code, recorder.Body.String())
	}
	var ids entryIDsResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &ids); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids.EntryIDs, want) {
		t.Fatalf("ID endpoint ordering got %v, want %v", ids.EntryIDs, want)
	}
}

// TestEntryContentChangedCursorPagination walks several entries that share a
// single content version timestamp using the (timestamp, entry id) keyset,
// asserting every row is returned exactly once.
func TestEntryContentChangedCursorPagination(t *testing.T) {
	api, db := newContentVersionQueryAPI(t)

	const sameVersionCount = 40
	sharedVersion := contentVersionTimestamps[2]
	if _, err := db.Exec(`DELETE FROM entries`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO entries (id, user_id, feed_id, hash, title, url, author, content, status,
			published_at, created_at, changed_at, content_changed_at, document_vectors)
		SELECT id, 1, 11, id::text, 'Shared version', 'https://example.org/' || id, '', 'body', 'unread',
			'2026-01-01 UTC', '2026-01-01 UTC', $1, $1, to_tsvector('shared')
		FROM generate_series(1, $2) AS id;
	`, sharedVersion, sameVersionCount); err != nil {
		t.Fatal(err)
	}

	pageSize := 7
	var collected []int64
	var cursorTime int64
	var cursorID int64
	for {
		query := "order=content_changed_at&direction=asc&limit=" + strconv.Itoa(pageSize)
		if len(collected) > 0 {
			query += "&content_changed_after=" + strconv.FormatInt(cursorTime, 10) +
				"&content_changed_after_entry_id=" + strconv.FormatInt(cursorID, 10)
		}

		recorder := entryQueryAPIRequest(api, http.MethodGet, "/v1/entries?"+query, "")
		if recorder.Code != http.StatusOK {
			t.Fatalf("Cursor page got status %d: %s", recorder.Code, recorder.Body.String())
		}
		var page entriesResponse
		if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Entries) == 0 {
			break
		}

		for _, entry := range page.Entries {
			if slices.Contains(collected, entry.ID) {
				t.Fatalf("Entry %d returned twice by the content cursor", entry.ID)
			}
			collected = append(collected, entry.ID)
		}

		last := page.Entries[len(page.Entries)-1]
		cursorTime = last.ContentChangedAt.Unix()
		cursorID = last.ID
	}

	if len(collected) != sameVersionCount {
		t.Fatalf("Cursor collected %d entries, want %d", len(collected), sameVersionCount)
	}
	if !slices.IsSorted(collected) {
		t.Fatalf("Cursor order is not stable: %v", collected)
	}

	// Reusing the final cursor returns an empty page, not a wrap-around.
	query := "order=content_changed_at&direction=asc&limit=" + strconv.Itoa(pageSize) +
		"&content_changed_after=" + strconv.FormatInt(cursorTime, 10) +
		"&content_changed_after_entry_id=" + strconv.FormatInt(cursorID, 10)
	recorder := entryQueryAPIRequest(api, http.MethodGet, "/v1/entries?"+query, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("Tail cursor got status %d: %s", recorder.Code, recorder.Body.String())
	}
	var tail entriesResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &tail); err != nil {
		t.Fatal(err)
	}
	if len(tail.Entries) != 0 {
		t.Fatalf("Tail cursor returned %d unexpected entries", len(tail.Entries))
	}
}

// TestEntryContentChangedCursorConcurrentPagination starts several pagers on
// the same cursor and runs them concurrently against a frozen fixture: the
// union of every traversal must still be each row exactly once.
func TestEntryContentChangedCursorConcurrentPagination(t *testing.T) {
	api, db := newContentVersionQueryAPI(t)

	const sameVersionCount = 60
	sharedVersion := contentVersionTimestamps[2]
	if _, err := db.Exec(`DELETE FROM entries`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO entries (id, user_id, feed_id, hash, title, url, author, content, status,
			published_at, created_at, changed_at, content_changed_at, document_vectors)
		SELECT id, 1, 11, id::text, 'Shared version', 'https://example.org/' || id, '', 'body', 'unread',
			'2026-01-01 UTC', '2026-01-01 UTC', $1, $1, to_tsvector('shared')
		FROM generate_series(1, $2) AS id;
	`, sharedVersion, sameVersionCount); err != nil {
		t.Fatal(err)
	}

	page := func(cursorTime int64, cursorID int64) entriesResponse {
		t.Helper()
		query := "order=content_changed_at&direction=asc&limit=9"
		if cursorID > 0 {
			query += "&content_changed_after=" + strconv.FormatInt(cursorTime, 10) +
				"&content_changed_after_entry_id=" + strconv.FormatInt(cursorID, 10)
		}
		recorder := entryQueryAPIRequest(api, http.MethodGet, "/v1/entries?"+query, "")
		if recorder.Code != http.StatusOK {
			t.Fatalf("Concurrent cursor page got status %d: %s", recorder.Code, recorder.Body.String())
		}
		var result entriesResponse
		if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}

	const pagerCount = 4
	var wg sync.WaitGroup
	results := make([][]int64, pagerCount)
	for pager := range pagerCount {
		wg.Add(1)
		go func() {
			defer wg.Done()

			var cursorTime int64
			var cursorID int64
			for {
				result := page(cursorTime, cursorID)
				if len(result.Entries) == 0 {
					return
				}
				for _, entry := range result.Entries {
					results[pager] = append(results[pager], entry.ID)
				}
				last := result.Entries[len(result.Entries)-1]
				cursorTime = last.ContentChangedAt.Unix()
				cursorID = last.ID
			}
		}()
	}
	wg.Wait()

	for pager, ids := range results {
		if len(ids) != sameVersionCount {
			t.Fatalf("Pager %d collected %d entries, want %d", pager, len(ids), sameVersionCount)
		}
		if !slices.IsSorted(ids) {
			t.Fatalf("Pager %d returned an unstable order: %v", pager, ids)
		}
		for i := range ids {
			if ids[i] != int64(i+1) {
				t.Fatalf("Pager %d skipped or repeated a row: %v", pager, ids)
			}
		}
	}
}

// TestEntryContentChangedCursorRejectsForeignUser confirms the content cursor
// inherits the per-user scope of every entry query.
func TestEntryContentChangedCursorRejectsForeignUser(t *testing.T) {
	api, _ := newContentVersionQueryAPI(t)

	query := "content_changed_after=" + strconv.FormatInt(contentVersionTimestamps[0].Unix(), 10)
	recorder := entryQueryAPIRequest(api, http.MethodGet, "/v1/entries?order=id&direction=asc&"+query, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("Got status %d: %s", recorder.Code, recorder.Body.String())
	}
	var result entriesResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	for _, entry := range result.Entries {
		if entry.UserID != 1 {
			t.Fatalf("Content cursor returned foreign user entry %d (user %d)", entry.ID, entry.UserID)
		}
	}
	if len(result.Entries) != 2 {
		ids := make([]int64, len(result.Entries))
		for i, entry := range result.Entries {
			ids[i] = entry.ID
		}
		t.Fatalf("Expected only user 1 rows 3 and 4, got %v", ids)
	}
}

// TestEntryContentChangedParameterValidation covers the invalid-parameter
// behavior. The ID endpoint runs the strict standalone validation, while the
// entry endpoint validates through parseEntryFilters like the other
// timestamp filters.
func TestEntryContentChangedParameterValidation(t *testing.T) {
	api, _ := newContentVersionQueryAPI(t)

	// Both endpoints reject out-of-range timestamps and invalid sort directions.
	for _, endpoint := range []string{"/v1/entries", "/v1/entries/ids"} {
		for _, query := range []string{
			"content_changed_after=" + strconv.FormatInt(maxEntryFilterTimestamp, 10),
			"order=content_changed_at&direction=sideways",
		} {
			t.Run(endpoint+"?"+query, func(t *testing.T) {
				recorder := entryQueryAPIRequest(api, http.MethodGet, endpoint+"?"+query, "")
				if recorder.Code != http.StatusBadRequest {
					t.Fatalf("Got status %d, want 400: %s", recorder.Code, recorder.Body.String())
				}
			})
		}
	}

	// The ID endpoint additionally enforces strict parameter types,
	// uniqueness and the cursor/timestamp pairing.
	for _, query := range []string{
		"content_changed_after=invalid",
		"content_changed_before=-1",
		"content_changed_after_entry_id=0",
		"content_changed_after_entry_id=-3",
		"content_changed_after_entry_id=5",
		"content_changed_after_entry_id=5&content_changed_after=0",
		"content_changed_after=1&content_changed_after=2",
	} {
		t.Run("/v1/entries/ids?"+query, func(t *testing.T) {
			recorder := entryQueryAPIRequest(api, http.MethodGet, "/v1/entries/ids?"+query, "")
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("Got status %d, want 400: %s", recorder.Code, recorder.Body.String())
			}
		})
	}
}

// TestEntryContentChangedCursorExcludesNoopRefreshes is the API counterpart
// of the storage test: a row whose changed_at moves on a state change but
// whose content version stays put must not be re-delivered to a content
// cursor that has already seen it.
func TestEntryContentChangedCursorExcludesNoopRefreshes(t *testing.T) {
	api, db := newContentVersionQueryAPI(t)

	// Full first sync from the epoch.
	epochCursor := time.Unix(0, 0).Unix()
	recorder := entryQueryAPIRequest(api, http.MethodGet,
		fmt.Sprintf("/v1/entries?order=content_changed_at&direction=asc&limit=100&content_changed_after=%d", epochCursor), "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("First sync got status %d: %s", recorder.Code, recorder.Body.String())
	}
	var firstPage entriesResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &firstPage); err != nil {
		t.Fatal(err)
	}
	if len(firstPage.Entries) != 4 {
		t.Fatalf("First sync expected 4 entries, got %d", len(firstPage.Entries))
	}

	// The client stores the high water mark: the greatest content version it
	// has downloaded, plus the tiebreak ID of the last row at that instant.
	last := firstPage.Entries[len(firstPage.Entries)-1]
	watermark := last.ContentChangedAt.Unix()
	watermarkID := last.ID

	// Simulate the user reading and starring everything: changed_at moves to
	// a later instant but content_changed_at must remain unchanged.
	if _, err := db.Exec(`UPDATE entries SET status='read', starred=true, changed_at='2026-03-01 UTC' WHERE user_id=1`); err != nil {
		t.Fatal(err)
	}

	// Re-issue the incremental content cursor from the stored water mark: no
	// entry may be delivered again.
	recorder = entryQueryAPIRequest(api, http.MethodGet,
		fmt.Sprintf("/v1/entries?order=content_changed_at&direction=asc&limit=100&content_changed_after=%d&content_changed_after_entry_id=%d", watermark, watermarkID), "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("Second sync got status %d: %s", recorder.Code, recorder.Body.String())
	}
	var secondPage entriesResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &secondPage); err != nil {
		t.Fatal(err)
	}
	if len(secondPage.Entries) != 0 {
		ids := make([]int64, len(secondPage.Entries))
		for i, entry := range secondPage.Entries {
			ids[i] = entry.ID
		}
		t.Fatalf("State changes leaked into the content cursor: %v", ids)
	}

	// And a plain changed_after cursor still observes the state changes.
	recorder = entryQueryAPIRequest(api, http.MethodGet,
		"/v1/entries?order=id&direction=asc&limit=100&changed_after="+strconv.FormatInt(contentVersionTimestamps[2].Unix(), 10), "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("changed_after sync got status %d: %s", recorder.Code, recorder.Body.String())
	}
	var changedPage entriesResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &changedPage); err != nil {
		t.Fatal(err)
	}
	if len(changedPage.Entries) != 4 {
		t.Fatalf("changed_after expected to keep surfacing the 4 state-changed rows, got %d", len(changedPage.Entries))
	}

	// A genuine upstream content edit finally advances the content version.
	if _, err := db.Exec(`UPDATE entries SET content='new body', content_changed_at='2026-03-02 UTC' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	recorder = entryQueryAPIRequest(api, http.MethodGet,
		fmt.Sprintf("/v1/entries?order=id&direction=asc&limit=100&content_changed_after=%d&content_changed_after_entry_id=%d", watermark, watermarkID), "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("Content edit sync got status %d: %s", recorder.Code, recorder.Body.String())
	}
	var editedPage entriesResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &editedPage); err != nil {
		t.Fatal(err)
	}
	if len(editedPage.Entries) != 1 || editedPage.Entries[0].ID != 1 {
		var ids []int64
		for _, entry := range editedPage.Entries {
			ids = append(ids, entry.ID)
		}
		t.Fatalf("Expected only the edited entry 1, got %v", ids)
	}
	if !strings.Contains(editedPage.Entries[0].Content, "new body") {
		t.Fatalf("Edited entry content not returned: %q", editedPage.Entries[0].Content)
	}
}
