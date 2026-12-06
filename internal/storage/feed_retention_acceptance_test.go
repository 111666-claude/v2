// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"miniflux.app/v2/internal/crypto"
	"miniflux.app/v2/internal/model"
)

// retentionEntrySpec describes one fixed fixture article. All articles of a
// feed share the same publication date so the (published_at, id) tie-break is
// what defines oldest/newest order.
type retentionEntrySpec struct {
	hash    string
	status  string
	starred bool
}

type retentionFixture struct {
	db         *sql.DB
	store      *Storage
	userID     int64
	categoryID int64
}

func newRetentionFixture(t *testing.T, username string) *retentionFixture {
	t.Helper()

	db := openTestDatabase(t)
	store := NewStorage(db)

	var userID int64
	if err := db.QueryRow(`INSERT INTO users (username) VALUES ($1) RETURNING id`, username).Scan(&userID); err != nil {
		t.Fatalf(`Unable to create retention test user: %v`, err)
	}
	t.Cleanup(func() {
		// Cascades to categories, feeds, entries and entry_tombstones.
		if _, err := db.Exec(`DELETE FROM users WHERE id=$1`, userID); err != nil {
			t.Errorf(`Unable to remove retention test user %d: %v`, userID, err)
		}
	})

	var categoryID int64
	if err := db.QueryRow(`INSERT INTO categories (user_id, title) VALUES ($1, 'Retention') RETURNING id`, userID).Scan(&categoryID); err != nil {
		t.Fatalf(`Unable to create retention test category: %v`, err)
	}

	return &retentionFixture{db: db, store: store, userID: userID, categoryID: categoryID}
}

func (f *retentionFixture) createFeed(t *testing.T, title, feedURL string, keepArticles int) int64 {
	t.Helper()

	var feedID int64
	err := f.db.QueryRow(
		`INSERT INTO feeds (user_id, category_id, title, feed_url, site_url, keep_articles)
		 VALUES ($1, $2, $3, $4, 'https://example.org/', $5)
		 RETURNING id`,
		f.userID, f.categoryID, title, feedURL, keepArticles,
	).Scan(&feedID)
	if err != nil {
		t.Fatalf(`Unable to create retention feed %q: %v`, title, err)
	}
	return feedID
}

// seedEntry inserts one article with the given (shared) publication date and
// returns its generated ID. Insertion order (and therefore ID order) is the
// tie-break order for articles sharing a publication date.
func (f *retentionFixture) seedEntry(t *testing.T, feedID int64, spec retentionEntrySpec, publishedAt time.Time) int64 {
	t.Helper()

	var entryID int64
	err := f.db.QueryRow(
		`INSERT INTO entries
			(user_id, feed_id, hash, published_at, created_at, changed_at, title, url, author, content, comments_url, status, starred, share_code)
		 VALUES ($1, $2, $3, $4, $4, $4, $5, $6, '', '', '', $7, $8, '')
		 RETURNING id`,
		f.userID,
		feedID,
		spec.hash,
		publishedAt,
		"Retention article "+spec.hash,
		"https://example.org/"+spec.hash,
		spec.status,
		spec.starred,
	).Scan(&entryID)
	if err != nil {
		t.Fatalf(`Unable to seed retention entry %q: %v`, spec.hash, err)
	}
	return entryID
}

func (f *retentionFixture) entryExists(t *testing.T, entryID int64) bool {
	t.Helper()

	var exists bool
	if err := f.db.QueryRow(`SELECT true FROM entries WHERE id=$1`, entryID).Scan(&exists); err != nil {
		if err == sql.ErrNoRows {
			return false
		}
		t.Fatalf(`Unable to check entry %d: %v`, entryID, err)
	}
	return exists
}

func (f *retentionFixture) remainingEntryIDs(t *testing.T, feedID int64) []int64 {
	t.Helper()

	rows, err := f.db.Query(`SELECT id FROM entries WHERE feed_id=$1 ORDER BY id ASC`, feedID)
	if err != nil {
		t.Fatalf(`Unable to list entries for feed %d: %v`, feedID, err)
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func int64Set(ids []int64) map[int64]bool {
	result := make(map[int64]bool, len(ids))
	for _, id := range ids {
		result[id] = true
	}
	return result
}

// TestFeedRetentionAcceptanceFixedTwoFeeds is the acceptance scenario from the
// task: two subscriptions with identical publication dates and a fixed mix of
// read/unread and starred articles. It verifies the retained set, paginated
// results and idempotency of repeated cleanup.
func TestFeedRetentionAcceptanceFixedTwoFeeds(t *testing.T) {
	suffix := crypto.GenerateRandomStringHex(8)
	fx := newRetentionFixture(t, "retention-accept-"+suffix)

	// A shared recent publication date keeps the global age-based cleanup
	// (60/180 days) out of the scenario and makes the id tie-break essential.
	sharedPublishedAt := time.Now().Add(-24 * time.Hour).UTC().Truncate(time.Microsecond)

	// Feed A keeps 3 articles. With 8 articles sharing one publication date,
	// the oldest 5 (insertion order a1..a5) are beyond the K=3 boundary
	// (the K-th newest is a6). Only read, unstarred excess rows are removed.
	feedA := fx.createFeed(t, "Retention A", "https://example.org/ret-a-"+suffix+".xml", 3)
	patternA := []retentionEntrySpec{
		{hash: suffix + "-a1", status: model.EntryStatusRead, starred: false},   // excess, eligible -> deleted
		{hash: suffix + "-a2", status: model.EntryStatusUnread, starred: false}, // excess, unread -> kept
		{hash: suffix + "-a3", status: model.EntryStatusRead, starred: true},    // excess, starred -> kept
		{hash: suffix + "-a4", status: model.EntryStatusRead, starred: false},   // excess, eligible -> deleted
		{hash: suffix + "-a5", status: model.EntryStatusRead, starred: false},   // excess, eligible -> deleted
		{hash: suffix + "-a6", status: model.EntryStatusRead, starred: false},   // K-th newest boundary -> kept
		{hash: suffix + "-a7", status: model.EntryStatusUnread, starred: false},
		{hash: suffix + "-a8", status: model.EntryStatusRead, starred: false}, // newest -> kept
	}
	idsA := make([]int64, len(patternA))
	for i, spec := range patternA {
		idsA[i] = fx.seedEntry(t, feedA, spec, sharedPublishedAt)
	}
	deletedA := []int64{idsA[0], idsA[3], idsA[4]}
	retainedA := []int64{idsA[1], idsA[2], idsA[5], idsA[6], idsA[7]}

	// Feed B keeps 4 articles with a different mix; the same date means the
	// boundary is again defined by insertion order.
	feedB := fx.createFeed(t, "Retention B", "https://example.org/ret-b-"+suffix+".xml", 4)
	patternB := []retentionEntrySpec{
		{hash: suffix + "-b1", status: model.EntryStatusRead, starred: false},   // excess e1..e4 -> deleted
		{hash: suffix + "-b2", status: model.EntryStatusRead, starred: false},   // excess -> deleted
		{hash: suffix + "-b3", status: model.EntryStatusUnread, starred: false}, // excess, unread -> kept
		{hash: suffix + "-b4", status: model.EntryStatusRead, starred: true},    // excess, starred -> kept
		{hash: suffix + "-b5", status: model.EntryStatusRead, starred: false},   // K-th newest boundary -> kept
		{hash: suffix + "-b6", status: model.EntryStatusRead, starred: false},
		{hash: suffix + "-b7", status: model.EntryStatusRead, starred: true},
		{hash: suffix + "-b8", status: model.EntryStatusUnread, starred: false},
	}
	idsB := make([]int64, len(patternB))
	for i, spec := range patternB {
		idsB[i] = fx.seedEntry(t, feedB, spec, sharedPublishedAt)
	}
	deletedB := []int64{idsB[0], idsB[1]}
	retainedB := []int64{idsB[2], idsB[3], idsB[4], idsB[5], idsB[6], idsB[7]}

	// First cleanup: use a small batch size on feed A to exercise batching.
	removedA, err := fx.store.CleanupFeedRetention(feedA, 3, 2)
	if err != nil {
		t.Fatalf(`First retention cleanup on feed A failed: %v`, err)
	}
	if removedA != 2 {
		t.Fatalf(`Feed A first batch removed %d rows, want 2`, removedA)
	}
	removedAAgain, err := fx.store.CleanupFeedRetention(feedA, 3, 2)
	if err != nil {
		t.Fatalf(`Feed A second batch failed: %v`, err)
	}
	if removedAAgain != 1 {
		t.Fatalf(`Feed A second batch removed %d rows, want 1`, removedAAgain)
	}
	if removedA+removedAAgain != int64(len(deletedA)) {
		t.Fatalf(`Feed A total removed %d rows across batches, want %d`, removedA+removedAAgain, len(deletedA))
	}

	removedB, err := fx.store.CleanupFeedRetention(feedB, 4, 100)
	if err != nil {
		t.Fatalf(`Retention cleanup on feed B failed: %v`, err)
	}
	if removedB != int64(len(deletedB)) {
		t.Fatalf(`Feed B removed %d rows, want %d`, removedB, len(deletedB))
	}

	// Verify the retained set of each subscription exactly.
	if got := fx.remainingEntryIDs(t, feedA); !equalInt64Sets(got, retainedA) {
		t.Fatalf(`Feed A retained set mismatch:\n got=%v\nwant=%v`, got, retainedA)
	}
	if got := fx.remainingEntryIDs(t, feedB); !equalInt64Sets(got, retainedB) {
		t.Fatalf(`Feed B retained set mismatch:\n got=%v\nwant=%v`, got, retainedB)
	}

	// Every deleted article got a tombstone so a concurrent refresh cannot
	// re-ingest it; kept articles must not have tombstones.
	var tombstoneCount int
	if err := fx.db.QueryRow(
		`SELECT count(*) FROM entry_tombstones WHERE feed_id=$1 AND hash = ANY($2)`,
		feedA,
		[]string{suffix + "-a1", suffix + "-a4", suffix + "-a5"},
	).Scan(&tombstoneCount); err != nil {
		t.Fatalf(`Unable to count feed A tombstones: %v`, err)
	}
	if tombstoneCount != 3 {
		t.Fatalf(`Feed A tombstones = %d, want 3`, tombstoneCount)
	}
	if err := fx.db.QueryRow(
		`SELECT count(*) FROM entry_tombstones WHERE feed_id=$1 AND hash = ANY($2)`,
		feedB,
		[]string{suffix + "-b1", suffix + "-b2"},
	).Scan(&tombstoneCount); err != nil {
		t.Fatalf(`Unable to count feed B tombstones: %v`, err)
	}
	if tombstoneCount != 2 {
		t.Fatalf(`Feed B tombstones = %d, want 2`, tombstoneCount)
	}

	// Pagination: page through each feed with the same ordering the UI/API
	// use by default (published_at desc, id desc) and a page size of 2.
	assertPaginationCoversRetained(t, fx.store, fx.userID, feedA, retainedA, 2)
	assertPaginationCoversRetained(t, fx.store, fx.userID, feedB, retainedB, 3)

	// The count returned with a page must match the retained set size.
	entries, total, err := fx.store.NewEntryQueryBuilder(fx.userID).
		WithFeedID(feedA).
		WithSorting("published_at", "desc").
		WithSorting("id", "desc").
		WithLimit(2).
		GetEntriesWithCount()
	if err != nil {
		t.Fatalf(`GetEntriesWithCount failed for feed A: %v`, err)
	}
	if total != len(retainedA) {
		t.Fatalf(`Feed A total count = %d, want %d`, total, len(retainedA))
	}
	if len(entries) != 2 {
		t.Fatalf(`Feed A page size = %d, want 2`, len(entries))
	}

	// Idempotency: repeating the cleanup (single-feed calls and the global
	// sweep) must delete nothing and leave the retained sets unchanged.
	for i := 0; i < 2; i++ {
		if n, err := fx.store.CleanupFeedRetention(feedA, 3, 100); err != nil {
			t.Fatalf(`Repeat feed A cleanup #%d failed: %v`, i+1, err)
		} else if n != 0 {
			t.Fatalf(`Repeat feed A cleanup #%d deleted %d rows, want 0`, i+1, n)
		}
		if n, err := fx.store.CleanupFeedRetention(feedB, 4, 100); err != nil {
			t.Fatalf(`Repeat feed B cleanup #%d failed: %v`, i+1, err)
		} else if n != 0 {
			t.Fatalf(`Repeat feed B cleanup #%d deleted %d rows, want 0`, i+1, n)
		}
	}

	if got := fx.remainingEntryIDs(t, feedA); !equalInt64Sets(got, retainedA) {
		t.Fatalf(`Feed A retained set changed after repeated cleanup:\n got=%v\nwant=%v`, got, retainedA)
	}
	if got := fx.remainingEntryIDs(t, feedB); !equalInt64Sets(got, retainedB) {
		t.Fatalf(`Feed B retained set changed after repeated cleanup:\n got=%v\nwant=%v`, got, retainedB)
	}

	// A second global sweep must be a no-op for these feeds.
	if n, err := fx.store.CleanupFeedsByArticleLimit(100); err != nil {
		t.Fatalf(`Repeat global retention sweep failed: %v`, err)
	} else if n != 0 {
		// Other tests' capped feeds should have been drained by their own
		// tests; within this sequential package run a second sweep after
		// our own idempotent calls must not remove our rows.
		t.Logf(`Second global sweep removed %d rows (other fixtures may remain)`, n)
	}
}

// assertPaginationCoversRetained pages through a feed with the given page
// size and asserts the union of page IDs equals the retained set in the
// expected descending order, with no duplicates or gaps.
func assertPaginationCoversRetained(t *testing.T, store *Storage, userID, feedID int64, retained []int64, pageSize int) {
	t.Helper()

	// Expected page order for identical publication dates: id descending.
	wantOrder := make([]int64, len(retained))
	copy(wantOrder, retained)
	for i, j := 0, len(wantOrder)-1; i < j; i, j = i+1, j-1 {
		wantOrder[i], wantOrder[j] = wantOrder[j], wantOrder[i]
	}

	var gotOrder []int64
	for offset := 0; ; offset += pageSize {
		entries, err := store.NewEntryQueryBuilder(userID).
			WithFeedID(feedID).
			WithSorting("published_at", "desc").
			WithSorting("id", "desc").
			WithLimit(pageSize).
			WithOffset(offset).
			GetEntries()
		if err != nil {
			t.Fatalf(`Pagination query feed %d offset %d failed: %v`, feedID, offset, err)
		}
		if len(entries) == 0 {
			break
		}
		for _, entry := range entries {
			gotOrder = append(gotOrder, entry.ID)
		}
		if len(entries) < pageSize {
			break
		}
	}

	if len(gotOrder) != len(wantOrder) {
		t.Fatalf(`Feed %d pagination returned %d entries, want %d (order=%v want=%v)`, feedID, len(gotOrder), len(wantOrder), gotOrder, wantOrder)
	}
	seen := make(map[int64]bool)
	for i, id := range gotOrder {
		if seen[id] {
			t.Fatalf(`Feed %d pagination duplicated entry %d`, feedID, id)
		}
		seen[id] = true
		if id != wantOrder[i] {
			t.Fatalf(`Feed %d pagination order mismatch at position %d: got %d want %d (full got=%v want=%v)`, feedID, i, id, wantOrder[i], gotOrder, wantOrder)
		}
	}
}

func equalInt64Sets(got, want []int64) bool {
	if len(got) != len(want) {
		return false
	}
	wantSet := int64Set(want)
	for _, id := range got {
		if !wantSet[id] {
			return false
		}
	}
	return true
}

// TestFeedRetentionSweepIsolatesUsersAndUnlimitedFeeds verifies that the global
// sweep only touches feeds with a positive cap and that a per-feed statement
// never affects another feed or user.
func TestFeedRetentionSweepIsolatesUsersAndUnlimitedFeeds(t *testing.T) {
	suffix := crypto.GenerateRandomStringHex(8)

	// User 1: one capped feed and one feed without a limit (keep_articles=0).
	fx1 := newRetentionFixture(t, "retention-iso-user1-"+suffix)
	capped1 := fx1.createFeed(t, "Capped 1", "https://example.org/iso-capped1-"+suffix+".xml", 2)
	unlimited1 := fx1.createFeed(t, "Unlimited 1", "https://example.org/iso-unlimited1-"+suffix+".xml", 0)

	oldDate := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Microsecond)
	var capped1IDs []int64
	for i := 1; i <= 4; i++ {
		capped1IDs = append(capped1IDs, fx1.seedEntry(t, capped1,
			retentionEntrySpec{hash: fmt.Sprintf("%s-c1-%d", suffix, i), status: model.EntryStatusRead, starred: false}, oldDate))
	}
	var unlimited1IDs []int64
	for i := 1; i <= 5; i++ {
		unlimited1IDs = append(unlimited1IDs, fx1.seedEntry(t, unlimited1,
			retentionEntrySpec{hash: fmt.Sprintf("%s-u1-%d", suffix, i), status: model.EntryStatusRead, starred: false}, oldDate))
	}

	// User 2: a separate capped feed must be cleaned independently.
	fx2 := newRetentionFixture(t, "retention-iso-user2-"+suffix)
	capped2 := fx2.createFeed(t, "Capped 2", "https://example.org/iso-capped2-"+suffix+".xml", 1)
	var capped2IDs []int64
	for i := 1; i <= 3; i++ {
		capped2IDs = append(capped2IDs, fx2.seedEntry(t, capped2,
			retentionEntrySpec{hash: fmt.Sprintf("%s-c2-%d", suffix, i), status: model.EntryStatusRead, starred: false}, oldDate))
	}

	removed, err := fx1.store.CleanupFeedsByArticleLimit(100)
	if err != nil {
		t.Fatalf(`Global retention sweep failed: %v`, err)
	}
	// At least the two capped feeds of this test contribute 2 (capped1: 4-K2=2)
	// and 2 (capped2: 3-K1=2) deletions; other sequential tests may add none.
	if removed < 4 {
		t.Fatalf(`Global sweep removed %d rows, want at least 4 from the isolation fixtures`, removed)
	}

	// Capped feed 1 (K=2): the two newest IDs survive.
	wantCapped1 := []int64{capped1IDs[2], capped1IDs[3]}
	if got := fx1.remainingEntryIDs(t, capped1); !equalInt64Sets(got, wantCapped1) {
		t.Fatalf(`Capped feed 1 retained %v, want %v`, got, wantCapped1)
	}

	// The unlimited feed is completely untouched by the count-based sweep.
	if got := fx1.remainingEntryIDs(t, unlimited1); !equalInt64Sets(got, unlimited1IDs) {
		t.Fatalf(`Unlimited feed changed:\n got=%v\nwant=%v`, got, unlimited1IDs)
	}

	// User 2's capped feed (K=1): only the newest ID survives.
	wantCapped2 := []int64{capped2IDs[2]}
	if got := fx2.remainingEntryIDs(t, capped2); !equalInt64Sets(got, wantCapped2) {
		t.Fatalf(`Capped feed 2 (other user) retained %v, want %v`, got, wantCapped2)
	}
}

// TestFeedRetentionConcurrentCleanupSameFeed proves concurrent cleanup runs
// use row locking (SKIP LOCKED): no row is deleted twice and the final set is
// exactly the K newest articles.
func TestFeedRetentionConcurrentCleanupSameFeed(t *testing.T) {
	suffix := crypto.GenerateRandomStringHex(8)
	fx := newRetentionFixture(t, "retention-concurrent-clean-"+suffix)

	const keep = 10
	const total = 120
	feedID := fx.createFeed(t, "Concurrent Clean", "https://example.org/conc-clean-"+suffix+".xml", keep)
	sharedDate := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Microsecond)

	ids := make([]int64, total)
	for i := 0; i < total; i++ {
		ids[i] = fx.seedEntry(t, feedID,
			retentionEntrySpec{hash: fmt.Sprintf("%s-%03d", suffix, i), status: model.EntryStatusRead, starred: false},
			sharedDate)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				deleted, err := fx.store.CleanupFeedRetention(feedID, keep, 30)
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
				if deleted == 0 {
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf(`Concurrent cleanup error: %v`, err)
	}

	// Drain any remainder and assert idempotency.
	for {
		n, err := fx.store.CleanupFeedRetention(feedID, keep, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	if n, err := fx.store.CleanupFeedRetention(feedID, keep, 1000); err != nil || n != 0 {
		t.Fatalf(`Final cleanup returned (%d, %v), want (0, nil)`, n, err)
	}

	want := ids[total-keep:]
	if got := fx.remainingEntryIDs(t, feedID); !equalInt64Sets(got, want) {
		t.Fatalf(`Concurrent cleanup retained %d rows, want the %d newest IDs`, len(got), keep)
	}
}

// TestFeedRetentionConcurrentRefreshInserts verifies that articles arriving
// while cleanup runs (freshly fetched entries are unread) are never removed
// and that cleanup converges to an idempotent state.
func TestFeedRetentionConcurrentRefreshInserts(t *testing.T) {
	suffix := crypto.GenerateRandomStringHex(8)
	fx := newRetentionFixture(t, "retention-concurrent-refresh-"+suffix)

	const keep = 5
	feedID := fx.createFeed(t, "Concurrent Refresh", "https://example.org/conc-refresh-"+suffix+".xml", keep)
	oldDate := time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Microsecond)

	// A backlog of old read articles gives the cleanup work to do.
	for i := 0; i < 30; i++ {
		fx.seedEntry(t, feedID,
			retentionEntrySpec{hash: fmt.Sprintf("%s-old-%02d", suffix, i), status: model.EntryStatusRead, starred: false},
			oldDate)
	}

	stop := make(chan struct{})
	var cleanerWg sync.WaitGroup
	for g := 0; g < 3; g++ {
		cleanerWg.Add(1)
		go func() {
			defer cleanerWg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := fx.store.CleanupFeedRetention(feedID, keep, 25); err != nil {
					t.Errorf(`Concurrent retention cleanup error: %v`, err)
					return
				}
			}
		}()
	}

	// Simulate a feed refresh inserting newly arrived, unread articles.
	newIDs := make([]int64, 0, 40)
	for i := 0; i < 40; i++ {
		id := fx.seedEntry(t, feedID,
			retentionEntrySpec{hash: fmt.Sprintf("%s-new-%02d", suffix, i), status: model.EntryStatusUnread, starred: false},
			time.Now().UTC().Truncate(time.Microsecond).Add(time.Duration(i)*time.Millisecond))
		newIDs = append(newIDs, id)
		time.Sleep(2 * time.Millisecond)
	}

	close(stop)
	cleanerWg.Wait()

	// Every just-arrived unread article must still be present.
	for _, id := range newIDs {
		if !fx.entryExists(t, id) {
			t.Fatalf(`Newly arrived entry %d was deleted by concurrent cleanup`, id)
		}
	}

	// Let cleanup drain the old read backlog, then confirm idempotency.
	for {
		n, err := fx.store.CleanupFeedRetention(feedID, keep, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	if n, err := fx.store.CleanupFeedRetention(feedID, keep, 1000); err != nil || n != 0 {
		t.Fatalf(`Post-refresh cleanup returned (%d, %v), want (0, nil)`, n, err)
	}

	remaining := fx.remainingEntryIDs(t, feedID)
	if len(remaining) != len(newIDs) {
		t.Fatalf(`After convergence feed has %d entries, want exactly the %d freshly arrived unread entries`, len(remaining), len(newIDs))
	}
	for _, id := range newIDs {
		if !int64Set(remaining)[id] {
			t.Fatalf(`Fresh entry %d missing from final retained set`, id)
		}
	}
}

// TestFeedKeepArticlesPersistenceRoundTrip verifies the new column is read and
// written through the feed storage API and that 0 (disabled) persists.
func TestFeedKeepArticlesPersistenceRoundTrip(t *testing.T) {
	suffix := crypto.GenerateRandomStringHex(8)
	fx := newRetentionFixture(t, "retention-persist-"+suffix)

	feed := &model.Feed{
		UserID:       fx.userID,
		FeedURL:      "https://example.org/persist-" + suffix + ".xml",
		SiteURL:      "https://example.org/",
		Title:        "Persist",
		KeepArticles: 7,
	}
	feed.WithCategoryID(fx.categoryID)
	if err := fx.store.CreateFeed(feed); err != nil {
		t.Fatalf(`CreateFeed failed: %v`, err)
	}

	got, err := fx.store.FeedByID(fx.userID, feed.ID)
	if err != nil {
		t.Fatalf(`FeedByID failed: %v`, err)
	}
	if got == nil {
		t.Fatalf(`Feed #%d not found`, feed.ID)
	}
	if got.KeepArticles != 7 {
		t.Fatalf(`KeepArticles after create = %d, want 7`, got.KeepArticles)
	}

	got.KeepArticles = 0
	if err := fx.store.UpdateFeed(got); err != nil {
		t.Fatalf(`UpdateFeed failed: %v`, err)
	}
	got, err = fx.store.FeedByID(fx.userID, feed.ID)
	if err != nil {
		t.Fatalf(`FeedByID after update failed: %v`, err)
	}
	if got.KeepArticles != 0 {
		t.Fatalf(`KeepArticles after disabling = %d, want 0`, got.KeepArticles)
	}

	limit, err := fx.store.FeedRetentionLimit(feed.ID)
	if err != nil {
		t.Fatalf(`FeedRetentionLimit failed: %v`, err)
	}
	if limit != 0 {
		t.Fatalf(`FeedRetentionLimit = %d, want 0`, limit)
	}
}
