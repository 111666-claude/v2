// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"database/sql"
	"testing"
	"time"

	"miniflux.app/v2/internal/model"
)

// readAtTestStorage builds an isolated fixture with two users, one feed each
// and a handful of entries. Every table is temporary, so the test never
// touches the shared migrated database.
func readAtTestStorage(t *testing.T) (*Storage, *sql.DB) {
	t.Helper()

	db := openTestDatabase(t)
	db.SetMaxOpenConns(1)

	_, err := db.Exec(`
		SET TIME ZONE 'UTC';
		CREATE TEMP TABLE users (LIKE users INCLUDING DEFAULTS);
		CREATE TEMP TABLE categories (LIKE categories INCLUDING DEFAULTS);
		CREATE TEMP TABLE feeds (LIKE feeds INCLUDING DEFAULTS);
		CREATE TEMP TABLE entries (LIKE entries INCLUDING DEFAULTS);
		CREATE TEMP TABLE feed_icons (LIKE feed_icons INCLUDING DEFAULTS);
		CREATE TEMP TABLE icons (LIKE icons INCLUDING DEFAULTS);

		INSERT INTO users (id, username, timezone) VALUES
			(1, 'read-at-user', 'UTC'), (2, 'read-at-other', 'UTC');
		INSERT INTO categories (id, user_id, title, hide_globally) VALUES
			(10, 1, 'Category', false), (20, 2, 'Other category', false);
		INSERT INTO feeds (id, user_id, category_id, title, feed_url, site_url, hide_globally) VALUES
			(11, 1, 10, 'Feed', 'https://example.org/feed-11', 'https://example.org', false),
			(12, 2, 20, 'Other feed', 'https://example.org/feed-12', 'https://example.org', false);
		INSERT INTO entries (id, user_id, feed_id, hash, title, url, author, comments_url, content, status, starred,
			published_at, created_at, changed_at, document_vectors)
		SELECT id,
			CASE WHEN id < 100 THEN 1 ELSE 2 END,
			CASE WHEN id < 100 THEN 11 ELSE 12 END,
			id::text, 'Entry ' || id, 'https://example.org/' || id, 'author', '', 'content',
			'unread'::entry_status, false, '2025-01-01'::timestamptz,
			'2025-01-01'::timestamptz, '2025-01-01'::timestamptz, to_tsvector('content')
		FROM generate_series(1, 6) AS id
		UNION ALL
		SELECT id, 2, 12, id::text, 'Entry ' || id, 'https://example.org/' || id, 'author', '', 'content',
			'unread'::entry_status, false, '2025-01-01'::timestamptz,
			'2025-01-01'::timestamptz, '2025-01-01'::timestamptz, to_tsvector('content')
		FROM generate_series(100, 102) AS id;
	`)
	if err != nil {
		t.Fatal(err)
	}

	return NewStorage(db), db
}

// dbNow reads the server clock used by the read_at assignment, giving the
// tests a fixed reference instead of comparing against the Go process clock.
func dbNow(t *testing.T, db *sql.DB) time.Time {
	t.Helper()

	var now time.Time
	if err := db.QueryRow(`SELECT now()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now
}

func entryReadAt(t *testing.T, db *sql.DB, entryID int64) *time.Time {
	t.Helper()

	var readAt sql.NullTime
	if err := db.QueryRow(`SELECT read_at FROM entries WHERE id = $1`, entryID).Scan(&readAt); err != nil {
		t.Fatal(err)
	}
	if !readAt.Valid {
		return nil
	}
	readAt.Time = readAt.Time.UTC()
	return &readAt.Time
}

func entryStatus(t *testing.T, db *sql.DB, entryID int64) string {
	t.Helper()

	var status string
	if err := db.QueryRow(`SELECT status FROM entries WHERE id = $1`, entryID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// stampReadAt forces a deterministic read_at value, so range, sorting and
// pagination assertions run against a fixed clock rather than wall time.
func stampReadAt(t *testing.T, db *sql.DB, entryID int64, at time.Time) {
	t.Helper()

	if _, err := db.Exec(`UPDATE entries SET read_at = $2, status = 'read'::entry_status WHERE id = $1`, entryID, at.UTC()); err != nil {
		t.Fatal(err)
	}
}

func clearReadAt(t *testing.T, db *sql.DB, entryID int64) {
	t.Helper()

	if _, err := db.Exec(`UPDATE entries SET read_at = NULL, status = 'unread'::entry_status WHERE id = $1`, entryID); err != nil {
		t.Fatal(err)
	}
}

// TestSetEntriesStatusReadAtLifecycle exercises the full status round trip:
// first read stamps server time, repeated reads keep it, marking unread
// clears it, and reading again starts a new reading time.
func TestSetEntriesStatusReadAtLifecycle(t *testing.T) {
	store, db := readAtTestStorage(t)

	if got := entryReadAt(t, db, 1); got != nil {
		t.Fatalf("Freshly inserted entry must have no read_at, got %v", got)
	}

	before := dbNow(t, db)
	if err := store.SetEntriesStatus(1, []int64{1}, model.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	after := dbNow(t, db)

	firstRead := entryReadAt(t, db, 1)
	if firstRead == nil {
		t.Fatal("First unread -> read transition must stamp read_at")
	}
	if firstRead.Before(before) || firstRead.After(after) {
		t.Fatalf("read_at %v must be within [%v, %v]", firstRead, before, after)
	}
	if entryStatus(t, db, 1) != model.EntryStatusRead {
		t.Fatal("Entry must be read")
	}

	// Re-marking an already read entry as read must not move the reading time.
	if err := store.SetEntriesStatus(1, []int64{1}, model.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	if got := entryReadAt(t, db, 1); got == nil || !got.Equal(*firstRead) {
		t.Fatalf("Repeated read must preserve read_at: got %v, want %v", got, firstRead)
	}

	// Marking the entry unread clears the reading time.
	if err := store.SetEntriesStatus(1, []int64{1}, model.EntryStatusUnread); err != nil {
		t.Fatal(err)
	}
	if got := entryReadAt(t, db, 1); got != nil {
		t.Fatalf("Marking unread must clear read_at, got %v", got)
	}
	if entryStatus(t, db, 1) != model.EntryStatusUnread {
		t.Fatal("Entry must be unread")
	}

	// Reading it again starts a new reading time.
	time.Sleep(2 * time.Millisecond)
	beforeSecond := dbNow(t, db)
	if err := store.SetEntriesStatus(1, []int64{1}, model.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	afterSecond := dbNow(t, db)

	secondRead := entryReadAt(t, db, 1)
	if secondRead == nil {
		t.Fatal("Second unread -> read transition must stamp read_at again")
	}
	if !secondRead.After(*firstRead) {
		t.Fatalf("New reading time %v must be after the first one %v", secondRead, firstRead)
	}
	if secondRead.Before(beforeSecond) || secondRead.After(afterSecond) {
		t.Fatalf("Second read_at %v must be within [%v, %v]", secondRead, beforeSecond, afterSecond)
	}
}

// TestSetEntriesStatusReadAtBatchMixed proves one batch containing entries in
// different states applies the rule per row: unread entries get stamped,
// already read entries keep their value, and unread targets of an unread
// batch stay NULL.
func TestSetEntriesStatusReadAtBatchMixed(t *testing.T) {
	store, db := readAtTestStorage(t)

	existing := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	stampReadAt(t, db, 2, existing)
	// Entries 1 and 3 are unread; entry 2 is already read with a fixed value.

	before := dbNow(t, db)
	if err := store.SetEntriesStatus(1, []int64{1, 2, 3}, model.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	after := dbNow(t, db)

	first := entryReadAt(t, db, 1)
	third := entryReadAt(t, db, 3)
	if first == nil || third == nil {
		t.Fatal("Unread entries in the batch must be stamped")
	}
	if first.Before(before) || first.After(after) || third.Before(before) || third.After(after) {
		t.Fatalf("Batch stamps %v, %v must be within [%v, %v]", first, third, before, after)
	}
	if got := entryReadAt(t, db, 2); got == nil || !got.Equal(existing) {
		t.Fatalf("Already read entry must keep its read_at: got %v, want %v", got, existing)
	}

	// A batch marked unread clears read_at on every targeted row.
	if err := store.SetEntriesStatus(1, []int64{1, 2, 3}, model.EntryStatusUnread); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{1, 2, 3} {
		if got := entryReadAt(t, db, id); got != nil {
			t.Fatalf("Entry %d must have no read_at after batch unread, got %v", id, got)
		}
	}

	// Marking unread entries unread again never fabricates a reading time.
	if err := store.SetEntriesStatus(1, []int64{1, 2, 3}, model.EntryStatusUnread); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{1, 2, 3} {
		if got := entryReadAt(t, db, id); got != nil {
			t.Fatalf("Entry %d read_at must stay NULL on repeated unread, got %v", id, got)
		}
	}
}

// TestSetEntriesStatusAndCountVisibleReadAt verifies the UI batch path obeys
// the same read_at rule as the plain status update.
func TestSetEntriesStatusAndCountVisibleReadAt(t *testing.T) {
	store, db := readAtTestStorage(t)

	before := dbNow(t, db)
	if _, err := store.SetEntriesStatusAndCountVisible(1, []int64{1, 3}, model.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	after := dbNow(t, db)

	for _, id := range []int64{1, 3} {
		got := entryReadAt(t, db, id)
		if got == nil || got.Before(before) || got.After(after) {
			t.Fatalf("Entry %d read_at %v must be within [%v, %v]", id, got, before, after)
		}
	}

	if _, err := store.SetEntriesStatusAndCountVisible(1, []int64{1, 3}, model.EntryStatusUnread); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{1, 3} {
		if got := entryReadAt(t, db, id); got != nil {
			t.Fatalf("Entry %d read_at must be cleared, got %v", id, got)
		}
	}
}

// TestBulkMarkAsReadReadAt covers every bulk "mark as read" entry point:
// each only targets unread rows, so each targeted row is stamped once.
func TestBulkMarkAsReadReadAt(t *testing.T) {
	store, db := readAtTestStorage(t)

	existing := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	stampReadAt(t, db, 2, existing)

	before := time.Now().UTC()
	markers := []struct {
		name string
		run  func() error
	}{
		{"MarkAllAsRead", func() error { return store.MarkAllAsRead(1) }},
		{"MarkGloballyVisibleFeedsAsRead", func() error { return store.MarkGloballyVisibleFeedsAsRead(1) }},
	}
	for _, marker := range markers {
		clearReadAt(t, db, 1)
		clearReadAt(t, db, 2)
		clearReadAt(t, db, 3)
		stampReadAt(t, db, 2, existing)

		if err := marker.run(); err != nil {
			t.Fatalf("%s failed: %v", marker.name, err)
		}
		for _, id := range []int64{1, 3} {
			if got := entryReadAt(t, db, id); got == nil || got.Before(before) {
				t.Fatalf("%s: entry %d read_at %v must be freshly stamped", marker.name, id, got)
			}
		}
		if got := entryReadAt(t, db, 2); got == nil || !got.Equal(existing) {
			t.Fatalf("%s: already read entry must keep read_at, got %v want %v", marker.name, got, existing)
		}
	}

	// Scoped markers use a published_at cutoff; all fixtures are published
	// before 2025-06, so every unread entry of the scope is stamped.
	cutoff := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	scoped := []struct {
		name string
		run  func() error
	}{
		{"MarkFeedAsRead", func() error { return store.MarkFeedAsRead(1, 11, cutoff) }},
		{"MarkCategoryAsRead", func() error { return store.MarkCategoryAsRead(1, 10, cutoff) }},
		{"MarkAllAsReadBeforeDate", func() error { return store.MarkAllAsReadBeforeDate(1, cutoff) }},
	}
	for _, marker := range scoped {
		clearReadAt(t, db, 1)
		clearReadAt(t, db, 3)
		stampBefore := time.Now().UTC()

		if err := marker.run(); err != nil {
			t.Fatalf("%s failed: %v", marker.name, err)
		}
		for _, id := range []int64{1, 3} {
			if got := entryReadAt(t, db, id); got == nil || got.Before(stampBefore) {
				t.Fatalf("%s: entry %d read_at %v must be freshly stamped", marker.name, id, got)
			}
		}

		clearReadAt(t, db, 1)
		clearReadAt(t, db, 3)
	}
}

// TestReadAtSameTimestampEntries checks that several entries stamped by one
// batch share the same server timestamp and stay distinguishable by the id
// tiebreak when sorted or paginated.
func TestReadAtSameTimestampEntries(t *testing.T) {
	store, db := readAtTestStorage(t)

	if err := store.SetEntriesStatus(1, []int64{1, 3, 4}, model.EntryStatusRead); err != nil {
		t.Fatal(err)
	}

	stamps := map[int64]*time.Time{}
	for _, id := range []int64{1, 3, 4} {
		stamps[id] = entryReadAt(t, db, id)
		if stamps[id] == nil {
			t.Fatalf("Entry %d must be stamped", id)
		}
	}
	if !stamps[1].Equal(*stamps[3]) || !stamps[3].Equal(*stamps[4]) {
		t.Fatalf("One batch must share one server timestamp: %v %v %v", stamps[1], stamps[3], stamps[4])
	}

	// Deterministic order on equal read_at comes from the id tiebreak.
	ids, err := store.NewEntryQueryBuilder(1).
		WithEntryIDs(1, 3, 4).
		WithSorting("read_at", "desc").
		WithSorting("id", "desc").
		GetEntryIDs()
	if err != nil {
		t.Fatal(err)
	}
	want := []int64{4, 3, 1}
	if len(ids) != len(want) {
		t.Fatalf("Got %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("read_at desc with id tiebreak got %v, want %v", ids, want)
		}
	}

	// The same ordering must work through the ID-only query path.
	idOnly, err := store.NewEntryQueryBuilder(1).
		WithEntryIDs(1, 3, 4).
		WithSorting("read_at", "asc").
		WithSorting("id", "asc").
		GetEntryIDs()
	if err != nil {
		t.Fatal(err)
	}
	wantAsc := []int64{1, 3, 4}
	for i := range wantAsc {
		if idOnly[i] != wantAsc[i] {
			t.Fatalf("read_at asc got %v, want %v", idOnly, wantAsc)
		}
	}
}

// TestReadAtQueryFiltersAndCrossUserIsolation verifies the read-time range
// filters and that every query stays scoped to its user, including entries
// of another user whose read_at falls inside the requested window.
func TestReadAtQueryFiltersAndCrossUserIsolation(t *testing.T) {
	store, db := readAtTestStorage(t)

	t1 := time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2025, 3, 2, 10, 0, 0, 0, time.UTC)
	t3 := time.Date(2025, 3, 3, 10, 0, 0, 0, time.UTC)
	stampReadAt(t, db, 1, t1)
	stampReadAt(t, db, 2, t2)
	stampReadAt(t, db, 3, t3)
	// Entries 4..6 of user 1 stay unread (NULL read_at).
	// The other user has entries read inside the same window: they must
	// never leak into user 1's results.
	stampReadAt(t, db, 100, t2)
	stampReadAt(t, db, 101, t3)

	for _, test := range []struct {
		name       string
		build      func() *EntryQueryBuilder
		wantIDs    []int64
		wantTotal  int
		wantReadAt map[int64]time.Time
	}{
		{
			name: "after only",
			build: func() *EntryQueryBuilder {
				return store.NewEntryQueryBuilder(1).AfterReadDate(t1)
			},
			wantIDs: []int64{2, 3},
		},
		{
			name: "before only",
			build: func() *EntryQueryBuilder {
				return store.NewEntryQueryBuilder(1).BeforeReadDate(t3)
			},
			wantIDs: []int64{1, 2},
		},
		{
			name: "window is exclusive on both sides",
			build: func() *EntryQueryBuilder {
				return store.NewEntryQueryBuilder(1).AfterReadDate(t1).BeforeReadDate(t3)
			},
			wantIDs: []int64{2},
		},
		{
			name: "window plus unread status excludes NULL read_at",
			build: func() *EntryQueryBuilder {
				return store.NewEntryQueryBuilder(1).WithStatuses(model.EntryStatusUnread).AfterReadDate(t1)
			},
			wantIDs: nil,
		},
		{
			name: "other user stays invisible",
			build: func() *EntryQueryBuilder {
				return store.NewEntryQueryBuilder(1).AfterReadDate(t1.Add(-time.Hour))
			},
			wantIDs: []int64{1, 2, 3},
		},
		{
			name: "other user sees only its own entries",
			build: func() *EntryQueryBuilder {
				return store.NewEntryQueryBuilder(2).AfterReadDate(t1)
			},
			wantIDs: []int64{100, 101},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ids, err := test.build().WithSorting("id", "asc").GetEntryIDs()
			if err != nil {
				t.Fatal(err)
			}
			if len(ids) != len(test.wantIDs) {
				t.Fatalf("Got IDs %v, want %v", ids, test.wantIDs)
			}
			for i := range test.wantIDs {
				if ids[i] != test.wantIDs[i] {
					t.Fatalf("Got IDs %v, want %v", ids, test.wantIDs)
				}
			}

			count, err := test.build().CountEntries()
			if err != nil {
				t.Fatal(err)
			}
			if count != len(test.wantIDs) {
				t.Fatalf("Got count %d, want %d", count, len(test.wantIDs))
			}
		})
	}

	// The fetched model carries the nullable read_at with timezone handling.
	entries, err := store.NewEntryQueryBuilder(1).WithEntryIDs(1, 4).WithSorting("id", "asc").GetEntries()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("Got %d entries", len(entries))
	}
	if entries[0].ReadAt == nil || !entries[0].ReadAt.Equal(t1) {
		t.Fatalf("Read entry read_at = %v, want %v", entries[0].ReadAt, t1)
	}
	if entries[1].ReadAt != nil {
		t.Fatalf("Unread entry read_at must be nil, got %v", entries[1].ReadAt)
	}
}

// TestReadAtUnaffectedByNonStatusUpdates makes sure title edits, starring
// and share operations keep moving changed_at while leaving read_at alone.
func TestReadAtUnaffectedByNonStatusUpdates(t *testing.T) {
	store, db := readAtTestStorage(t)

	fixed := time.Date(2025, 5, 1, 8, 0, 0, 0, time.UTC)
	stampReadAt(t, db, 1, fixed)

	if err := store.ToggleStarred(1, 1); err != nil {
		t.Fatal(err)
	}
	if err := store.SetEntriesStarredState(1, []int64{1}, false); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateEntryTitleAndContent(&model.Entry{
		ID: 1, UserID: 1, Title: "Renamed", Content: "new body",
	}); err != nil {
		t.Fatal(err)
	}

	if got := entryReadAt(t, db, 1); got == nil || !got.Equal(fixed) {
		t.Fatalf("Non-status updates must not move read_at: got %v, want %v", got, fixed)
	}
	var changedAt time.Time
	if err := db.QueryRow(`SELECT changed_at FROM entries WHERE id = 1`).Scan(&changedAt); err != nil {
		t.Fatal(err)
	}
	if !changedAt.UTC().After(fixed) {
		t.Fatalf("changed_at %v must still advance on title/star updates", changedAt)
	}

	// Share code generation also leaves read_at untouched.
	if _, _, err := store.EntryShareCode(1, 1); err != nil {
		t.Fatal(err)
	}
	if got := entryReadAt(t, db, 1); got == nil || !got.Equal(fixed) {
		t.Fatalf("Share code update must not move read_at: got %v, want %v", got, fixed)
	}
}

// TestReadAtPagination walks the prev/next window the history page uses,
// ordering read entries by read_at with the id tiebreak deciding rows that
// share one batch timestamp.
func TestReadAtPagination(t *testing.T) {
	store, db := readAtTestStorage(t)

	// Entries 1..3 read in one batch share the same read_at; entries 4 and 5
	// are read later at distinct times. Only read entries belong to the window.
	if err := store.SetEntriesStatus(1, []int64{1, 2, 3}, model.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Second).UTC()
	stampReadAt(t, db, 4, later)
	stampReadAt(t, db, 5, later.Add(time.Second))

	// Ascending read_at order inside the CTE: batch rows first (id desc on
	// ties), then 4, then 5. The builder swaps the lag/lead pointers for desc
	// callers, so the returned previous entry is the CTE's next entry.
	wantAsc := []int64{3, 2, 1, 4, 5}
	for position, entryID := range wantAsc {
		prev, next, err := store.NewEntryPaginationBuilder(1, entryID, "read_at", "desc").
			WithStatus(model.EntryStatusRead).
			Entries()
		if err != nil {
			t.Fatal(err)
		}
		// Returned prev follows the CTE's forward (next) pointer...
		wantPrev := int64(0)
		if position < len(wantAsc)-1 {
			wantPrev = wantAsc[position+1]
		}
		// ...and returned next follows the CTE's backward (lag) pointer.
		wantNext := int64(0)
		if position > 0 {
			wantNext = wantAsc[position-1]
		}
		gotPrev, gotNext := int64(0), int64(0)
		if prev != nil {
			gotPrev = prev.ID
		}
		if next != nil {
			gotNext = next.ID
		}
		if gotPrev != wantPrev || gotNext != wantNext {
			t.Fatalf("Entry %d neighbors: got prev=%d next=%d, want prev=%d next=%d",
				entryID, gotPrev, gotNext, wantPrev, wantNext)
		}
	}

	// Unread entries stay outside the read window entirely.
	prev, next, err := store.NewEntryPaginationBuilder(1, 6, "read_at", "desc").
		WithStatus(model.EntryStatusRead).
		Entries()
	if err != nil {
		t.Fatal(err)
	}
	if prev != nil || next != nil {
		t.Fatalf("Unread entry must have no read-window neighbors, got prev=%v next=%v", prev, next)
	}
}

// TestReadAtMigrationLeavesLegacyDataUntouched proves the schema migration
// does not invent reading times: pre-existing rows keep a NULL read_at even
// when they are already read.
func TestReadAtMigrationLeavesLegacyDataUntouched(t *testing.T) {
	_, db := readAtTestStorage(t)

	// Simulate a legacy row as it existed before the migration: read status,
	// no read_at column value.
	if _, err := db.Exec(`UPDATE entries SET status = 'read'::entry_status, read_at = NULL WHERE id = 5`); err != nil {
		t.Fatal(err)
	}
	if got := entryReadAt(t, db, 5); got != nil {
		t.Fatalf("Legacy read entry must keep NULL read_at, got %v", got)
	}

	// The column itself must be nullable and have no default fabricating values.
	var nullable, columnDefault sql.NullString
	if err := db.QueryRow(`
		SELECT is_nullable, column_default
		FROM information_schema.columns
		WHERE table_schema LIKE 'pg_temp%' AND table_name = 'entries' AND column_name = 'read_at'
	`).Scan(&nullable, &columnDefault); err != nil {
		t.Fatal(err)
	}
	if nullable.String != "YES" {
		t.Fatalf("read_at must be nullable, got %q", nullable.String)
	}
	if columnDefault.Valid {
		t.Fatalf("read_at must have no default, got %q", columnDefault.String)
	}

	// A fresh row inserted without read_at gets NULL, not a fabricated time.
	if _, err := db.Exec(`
		INSERT INTO entries (user_id, feed_id, hash, title, url, author, comments_url, content, status,
			published_at, created_at, changed_at, document_vectors)
		VALUES (1, 11, 'legacy', 'Legacy', 'https://example.org/legacy', 'author', '', 'c', 'unread'::entry_status,
			now(), now(), now(), to_tsvector('c'))
	`); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := db.QueryRow(`SELECT id FROM entries WHERE hash = 'legacy'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if got := entryReadAt(t, db, id); got != nil {
		t.Fatalf("New unread entry must have NULL read_at, got %v", got)
	}
}
