// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"slices"
	"testing"
	"time"

	"miniflux.app/v2/internal/model"
)

// Fixed timestamps used by the content version tests. Every version
// advancement lands on a distinct, well-known instant so the assertions do
// not depend on the wall clock.
var (
	contentVersionCreatedAt   = time.Date(2026, time.January, 1, 10, 0, 0, 0, time.UTC)
	contentVersionRefreshedAt = time.Date(2026, time.January, 2, 10, 0, 0, 0, time.UTC)
	contentVersionEditedAt    = time.Date(2026, time.January, 3, 10, 0, 0, 0, time.UTC)
	contentVersionStatusAt    = time.Date(2026, time.January, 4, 10, 0, 0, 0, time.UTC)
)

// useFixedClock pins the storage clock for the duration of the test.
func useFixedClock(t *testing.T, at time.Time) {
	t.Helper()

	previous := nowFunc
	nowFunc = func() time.Time { return at }
	t.Cleanup(func() { nowFunc = previous })
}

// newContentVersionStorage prepares isolated temp tables and pins the clock
// at the entry creation instant.
func newContentVersionStorage(t *testing.T) *Storage {
	t.Helper()

	db := openTestDatabase(t)
	db.SetMaxOpenConns(1)

	_, err := db.Exec(`
		SET TIME ZONE 'UTC';
		CREATE TEMP TABLE users (LIKE users INCLUDING DEFAULTS);
		CREATE TEMP TABLE categories (LIKE categories INCLUDING DEFAULTS);
		CREATE TEMP TABLE feeds (LIKE feeds INCLUDING DEFAULTS);
		CREATE TEMP TABLE entries (LIKE entries INCLUDING DEFAULTS);
		CREATE TEMP TABLE enclosures (LIKE enclosures INCLUDING DEFAULTS INCLUDING INDEXES);
		CREATE TEMP TABLE entry_tombstones (LIKE entry_tombstones INCLUDING DEFAULTS);
		CREATE TEMP TABLE feed_icons (LIKE feed_icons INCLUDING DEFAULTS);
		CREATE TEMP TABLE icons (LIKE icons INCLUDING DEFAULTS);

		INSERT INTO users (id, username) VALUES (1, 'content-version-user'), (2, 'content-version-other');
		INSERT INTO categories (id, user_id, title) VALUES (10, 1, 'Category'), (20, 2, 'Other category');
		INSERT INTO feeds (id, user_id, category_id, title, feed_url, site_url) VALUES
			(11, 1, 10, 'Feed', 'https://example.org/feed-11', 'https://example.org'),
			(12, 2, 20, 'Other feed', 'https://example.org/feed-12', 'https://example.org');
	`)
	if err != nil {
		t.Fatal(err)
	}

	useFixedClock(t, contentVersionCreatedAt)
	return NewStorage(db)
}

func contentVersionEntry(title, content string, enclosures ...string) *model.Entry {
	entry := model.NewEntry()
	entry.Hash = "same-guid"
	entry.Title = title
	entry.URL = "https://example.org/article"
	entry.Content = content
	entry.Date = contentVersionCreatedAt.Add(-time.Hour)
	for _, url := range enclosures {
		entry.Enclosures = append(entry.Enclosures, &model.Enclosure{URL: url, MimeType: "audio/mpeg"})
	}
	return entry
}

// refreshEntry stores or refreshes a single entry through the same code path
// as the feed crawler.
func refreshEntry(t *testing.T, store *Storage, entry *model.Entry) {
	t.Helper()

	if _, err := store.RefreshFeedEntries(1, 11, model.Entries{entry}, true); err != nil {
		t.Fatalf("RefreshFeedEntries failed: %v", err)
	}
}

// entryByHash reloads the stored entry with its enclosures.
func entryByHash(t *testing.T, store *Storage, hash string) *model.Entry {
	t.Helper()

	entry, err := store.NewEntryQueryBuilder(1).
		WithFeedID(11).
		WithEnclosures().
		WithSorting("id", "asc").
		GetEntry()
	if err != nil {
		t.Fatalf("Unable to reload entry: %v", err)
	}
	if entry == nil || entry.Hash != hash {
		t.Fatalf("Entry with hash %q not found", hash)
	}
	return entry
}

// TestContentVersionAdvancesOnUpstreamContentChange verifies that an actual
// upstream change to title, body or enclosures bumps the content version,
// while a no-difference refresh leaves it untouched.
func TestContentVersionAdvancesOnUpstreamContentChange(t *testing.T) {
	store := newContentVersionStorage(t)

	refreshEntry(t, store, contentVersionEntry("Original title", "Original body", "https://example.org/audio.mp3"))
	entry := entryByHash(t, store, "same-guid")
	if !entry.ContentChangedAt.Equal(contentVersionCreatedAt) {
		t.Fatalf("New entry content version = %v, want %v", entry.ContentChangedAt, contentVersionCreatedAt)
	}
	if !entry.ChangedAt.Equal(contentVersionCreatedAt) {
		t.Fatalf("New entry changed_at = %v, want %v", entry.ChangedAt, contentVersionCreatedAt)
	}

	// A repeated fetch carrying identical upstream data must not advance any clock.
	useFixedClock(t, contentVersionRefreshedAt)
	refreshEntry(t, store, contentVersionEntry("Original title", "Original body", "https://example.org/audio.mp3"))
	entry = entryByHash(t, store, "same-guid")
	if !entry.ContentChangedAt.Equal(contentVersionCreatedAt) {
		t.Fatalf("No-op refresh moved content version to %v", entry.ContentChangedAt)
	}

	// A body change advances the content version to the refresh instant.
	refreshEntry(t, store, contentVersionEntry("Original title", "Updated body", "https://example.org/audio.mp3"))
	entry = entryByHash(t, store, "same-guid")
	if !entry.ContentChangedAt.Equal(contentVersionRefreshedAt) {
		t.Fatalf("Body change did not advance content version: got %v, want %v", entry.ContentChangedAt, contentVersionRefreshedAt)
	}
	bodyVersion := entry.ContentChangedAt

	// A title change advances it again.
	useFixedClock(t, contentVersionEditedAt)
	refreshEntry(t, store, contentVersionEntry("Updated title", "Updated body", "https://example.org/audio.mp3"))
	entry = entryByHash(t, store, "same-guid")
	if !entry.ContentChangedAt.Equal(contentVersionEditedAt) {
		t.Fatalf("Title change did not advance content version: got %v, want %v", entry.ContentChangedAt, contentVersionEditedAt)
	}

	// Another identical fetch keeps the latest version.
	useFixedClock(t, contentVersionStatusAt)
	refreshEntry(t, store, contentVersionEntry("Updated title", "Updated body", "https://example.org/audio.mp3"))
	entry = entryByHash(t, store, "same-guid")
	if !entry.ContentChangedAt.Equal(contentVersionEditedAt) {
		t.Fatalf("No-op refresh after edit moved content version to %v", entry.ContentChangedAt)
	}
	if !bodyVersion.Before(entry.ContentChangedAt) {
		t.Fatalf("Expected monotonically increasing versions, body=%v current=%v", bodyVersion, entry.ContentChangedAt)
	}
}

// TestContentVersionAdvancesOnEnclosureChange treats attachments as upstream
// content: adding, replacing or removing an enclosure bumps the version.
func TestContentVersionAdvancesOnEnclosureChange(t *testing.T) {
	store := newContentVersionStorage(t)

	refreshEntry(t, store, contentVersionEntry("Title", "Body"))
	entry := entryByHash(t, store, "same-guid")
	createdVersion := entry.ContentChangedAt
	if len(entry.Enclosures) != 0 {
		t.Fatalf("New entry should have no enclosure, got %d", len(entry.Enclosures))
	}

	// Adding an enclosure is an upstream content change.
	useFixedClock(t, contentVersionRefreshedAt)
	refreshEntry(t, store, contentVersionEntry("Title", "Body", "https://example.org/episode-1.mp3"))
	entry = entryByHash(t, store, "same-guid")
	if !entry.ContentChangedAt.Equal(contentVersionRefreshedAt) {
		t.Fatalf("Added enclosure did not advance content version: got %v", entry.ContentChangedAt)
	}
	if len(entry.Enclosures) != 1 || entry.Enclosures[0].URL != "https://example.org/episode-1.mp3" {
		t.Fatalf("Unexpected enclosures after add: %+v", entry.Enclosures)
	}

	// Replacing the enclosure URL bumps the version again.
	useFixedClock(t, contentVersionEditedAt)
	refreshEntry(t, store, contentVersionEntry("Title", "Body", "https://example.org/episode-2.mp3"))
	entry = entryByHash(t, store, "same-guid")
	if !entry.ContentChangedAt.Equal(contentVersionEditedAt) {
		t.Fatalf("Replaced enclosure did not advance content version: got %v", entry.ContentChangedAt)
	}
	if len(entry.Enclosures) != 1 || entry.Enclosures[0].URL != "https://example.org/episode-2.mp3" {
		t.Fatalf("Unexpected enclosures after replace: %+v", entry.Enclosures)
	}

	// Removing every enclosure is also a content change.
	useFixedClock(t, contentVersionStatusAt)
	refreshEntry(t, store, contentVersionEntry("Title", "Body"))
	entry = entryByHash(t, store, "same-guid")
	if !entry.ContentChangedAt.Equal(contentVersionStatusAt) {
		t.Fatalf("Removed enclosure did not advance content version: got %v", entry.ContentChangedAt)
	}
	if len(entry.Enclosures) != 0 {
		t.Fatalf("Expected no enclosures after removal, got %d", len(entry.Enclosures))
	}

	// Re-fetching the enclosure-less entry changes nothing.
	refreshEntry(t, store, contentVersionEntry("Title", "Body"))
	entry = entryByHash(t, store, "same-guid")
	if !entry.ContentChangedAt.Equal(contentVersionStatusAt) {
		t.Fatalf("No-op enclosure refresh moved content version to %v", entry.ContentChangedAt)
	}
	if !createdVersion.Before(contentVersionStatusAt) {
		t.Fatal("Version clock did not stay monotonic")
	}
}

// TestContentVersionIgnoresStatusAndStarredChanges proves user state changes
// move changed_at but never the content version.
func TestContentVersionIgnoresStatusAndStarredChanges(t *testing.T) {
	store := newContentVersionStorage(t)

	refreshEntry(t, store, contentVersionEntry("Title", "Body"))
	entry := entryByHash(t, store, "same-guid")
	contentVersion := entry.ContentChangedAt

	useFixedClock(t, contentVersionStatusAt)
	if err := store.SetEntriesStatus(1, []int64{entry.ID}, model.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	if err := store.SetEntriesStarredState(1, []int64{entry.ID}, true); err != nil {
		t.Fatal(err)
	}

	entry = entryByHash(t, store, "same-guid")
	if !entry.ChangedAt.Equal(contentVersionStatusAt) {
		t.Fatalf("Status/starred change did not move changed_at: got %v, want %v", entry.ChangedAt, contentVersionStatusAt)
	}
	if !entry.ContentChangedAt.Equal(contentVersion) {
		t.Fatalf("Status/starred change moved content version to %v, want %v", entry.ContentChangedAt, contentVersion)
	}
	if entry.Status != model.EntryStatusRead || !entry.Starred {
		t.Fatalf("Unexpected entry state: status=%q starred=%v", entry.Status, entry.Starred)
	}
}

// TestContentVersionCursorPaginatesSameTimestamp walks the keyset cursor
// across many entries that share one version timestamp, asserting no row is
// skipped or repeated even when the pages are interleaved.
func TestContentVersionCursorPaginatesSameTimestamp(t *testing.T) {
	store := newContentVersionStorage(t)

	const total = 25
	entries := make(model.Entries, 0, total)
	for i := range total {
		entries = append(entries, contentVersionEntry("Title", "Body"))
		// Distinct hashes are required by the (feed_id, hash) unique constraint.
		entries[i].Hash = "guid-" + string(rune('a'+i))
	}
	if _, err := store.RefreshFeedEntries(1, 11, entries, true); err != nil {
		t.Fatalf("RefreshFeedEntries failed: %v", err)
	}

	// Every entry shares the creation instant: the ID tiebreak is what makes
	// pagination deterministic.
	pageSize := 7
	var seen []int64
	var cursorTime time.Time
	var cursorID int64
	firstPage := true

	for {
		builder := store.NewEntryQueryBuilder(1).
			WithSorting("content_changed_at", "asc").
			WithSorting("id", "asc").
			WithLimit(pageSize)
		if !firstPage {
			builder.AfterContentChangedCursor(cursorTime, cursorID)
		}

		page, err := builder.GetEntries()
		if err != nil {
			t.Fatalf("Cursor page failed: %v", err)
		}
		if len(page) == 0 {
			break
		}

		for _, entry := range page {
			for _, existing := range seen {
				if existing == entry.ID {
					t.Fatalf("Entry %d returned twice by the cursor", entry.ID)
				}
			}
			seen = append(seen, entry.ID)
		}

		last := page[len(page)-1]
		cursorTime = last.ContentChangedAt
		cursorID = last.ID
		firstPage = false
	}

	if len(seen) != total {
		t.Fatalf("Cursor traversal returned %d entries, want %d", len(seen), total)
	}

	// The shared BIGSERIAL sequence assigns arbitrary IDs, but they were
	// inserted in order, so the tiebreak must return them ascending.
	if !slices.IsSorted(seen) {
		t.Fatalf("Cursor order is not stable: %v", seen)
	}

	// Continuing past the last row returns nothing instead of wrapping around.
	tail, err := store.NewEntryQueryBuilder(1).
		WithSorting("content_changed_at", "asc").
		WithSorting("id", "asc").
		WithLimit(pageSize).
		AfterContentChangedCursor(cursorTime, cursorID).
		GetEntries()
	if err != nil {
		t.Fatalf("Tail cursor query failed: %v", err)
	}
	if len(tail) != 0 {
		t.Fatalf("Cursor past the last row returned %d entries", len(tail))
	}
}

// TestContentVersionCursorIsolatesUsers ensures the sync cursor only ever
// returns entries owned by the authenticated user.
func TestContentVersionCursorIsolatesUsers(t *testing.T) {
	store := newContentVersionStorage(t)

	refreshEntry(t, store, contentVersionEntry("Mine", "Body"))

	otherEntry := contentVersionEntry("Theirs", "Body")
	otherEntry.Hash = "other-guid"
	if _, err := store.RefreshFeedEntries(2, 12, model.Entries{otherEntry}, true); err != nil {
		t.Fatalf("RefreshFeedEntries failed: %v", err)
	}

	entries, err := store.NewEntryQueryBuilder(1).
		WithSorting("content_changed_at", "asc").
		WithSorting("id", "asc").
		AfterContentChangedCursor(contentVersionCreatedAt.Add(-time.Minute), 0).
		GetEntries()
	if err != nil {
		t.Fatalf("Cursor query failed: %v", err)
	}
	if len(entries) != 1 || entries[0].UserID != 1 || entries[0].Title != "Mine" {
		t.Fatalf("Cursor leaked another user's entries: %+v", entries)
	}

	// The other user sees only their own row through the same cursor.
	entries, err = store.NewEntryQueryBuilder(2).
		WithSorting("content_changed_at", "asc").
		WithSorting("id", "asc").
		AfterContentChangedCursor(contentVersionCreatedAt.Add(-time.Minute), 0).
		GetEntries()
	if err != nil {
		t.Fatalf("Cursor query failed: %v", err)
	}
	if len(entries) != 1 || entries[0].UserID != 2 || entries[0].Title != "Theirs" {
		t.Fatalf("Cursor returned the wrong user's entries: %+v", entries)
	}
}

// TestContentVersionBackfillSimulatesMigration reproduces migration v138 on a
// pre-migration row: backfilled entries get a finite content version so a
// first full sync with an epoch cursor still reaches them. It uses an
// independently named temp table and never runs unqualified DROP/RENAME on
// "entries", so the shared database cannot be affected.
func TestContentVersionBackfillSimulatesMigration(t *testing.T) {
	store := newContentVersionStorage(t)

	if _, err := store.db.Exec(`
		CREATE TEMP TABLE legacy_entries (
			id bigint,
			user_id int,
			feed_id bigint,
			hash text,
			title text,
			url text,
			content text,
			status text,
			published_at timestamptz,
			created_at timestamptz,
			changed_at timestamptz
		);
		INSERT INTO legacy_entries
		VALUES (100, 1, 11, 'legacy-guid', 'Legacy', 'https://example.org/legacy', 'Old body', 'unread',
			'2024-01-01 UTC', '2024-01-02 UTC', '2024-01-03 UTC');
	`); err != nil {
		t.Fatal(err)
	}

	// Apply the same statements as migration v138 on the legacy structure.
	if _, err := store.db.Exec(`
		ALTER TABLE legacy_entries ADD COLUMN content_changed_at timestamp with time zone;
		UPDATE legacy_entries SET content_changed_at = created_at WHERE content_changed_at IS NULL;
		ALTER TABLE legacy_entries ALTER COLUMN content_changed_at SET NOT NULL;
	`); err != nil {
		t.Fatalf("Backfill migration failed: %v", err)
	}

	// A first full sync from the epoch must still reach the backfilled row.
	var backfilledID int64
	var backfilledVersion time.Time
	err := store.db.QueryRow(`
		SELECT id, content_changed_at
		FROM legacy_entries
		WHERE (content_changed_at, id) > ($1, 0)
		ORDER BY content_changed_at ASC, id ASC
	`, time.Unix(0, 0)).Scan(&backfilledID, &backfilledVersion)
	if err != nil {
		t.Fatalf("First full sync failed: %v", err)
	}
	if backfilledID != 100 {
		t.Fatalf("Backfilled entry missing from first full sync: id=%d", backfilledID)
	}

	wantCreatedAt := time.Date(2024, time.January, 2, 0, 0, 0, 0, time.UTC)
	if !backfilledVersion.Equal(wantCreatedAt) {
		t.Fatalf("Backfilled content version = %v, want created_at %v", backfilledVersion, wantCreatedAt)
	}

	// Every row is NOT NULL after backfill, so no content version is ever zero.
	var nullVersions int
	if err := store.db.QueryRow(`SELECT count(*) FROM legacy_entries WHERE content_changed_at IS NULL`).Scan(&nullVersions); err != nil {
		t.Fatal(err)
	}
	if nullVersions != 0 {
		t.Fatalf("Backfill left %d rows without a content version", nullVersions)
	}
}
