// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"database/sql"
	"os"
	"testing"
	"time"

	"miniflux.app/v2/internal/crypto"
	"miniflux.app/v2/internal/model"
)

// testEntryDate returns a fixed, distinct publication date for synthetic
// entries, far enough in the past to avoid colliding with scheduler logic.
func testEntryDate(day int) time.Time {
	return time.Date(2025, time.January, day, 10, 0, 0, 0, time.UTC)
}

// TestDuplicateFeedCopiesEntriesIndependently verifies that an explicit feed
// duplication creates a second feed with independent entries: reading or
// deleting entries on one side never changes the other side's state or
// unread counters.
func TestDuplicateFeedCopiesEntriesIndependently(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("Set TEST_DATABASE_URL to a migrated PostgreSQL database to run storage integration tests")
	}

	db, err := sql.Open("postgres", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store := NewStorage(db)

	suffix := crypto.GenerateRandomStringHex(10)
	username := "duplicate_feed_user_" + suffix

	var userID, sourceCategoryID, targetCategoryID int64
	if err := db.QueryRow(`INSERT INTO users (username) VALUES ($1) RETURNING id`, username).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(`DELETE FROM users WHERE id=$1`, userID); err != nil {
			t.Errorf(`Unable to remove user %d: %v`, userID, err)
		}
	})

	if err := db.QueryRow(`INSERT INTO categories (user_id, title) VALUES ($1, 'Source category') RETURNING id`, userID).Scan(&sourceCategoryID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`INSERT INTO categories (user_id, title) VALUES ($1, 'Target category') RETURNING id`, userID).Scan(&targetCategoryID); err != nil {
		t.Fatal(err)
	}

	sourceFeed := &model.Feed{
		UserID:         userID,
		FeedURL:        "https://example.org/channel-" + suffix + ".xml",
		SiteURL:        "https://example.org/",
		Title:          "Source feed",
		Category:       &model.Category{ID: sourceCategoryID},
		BlocklistRules: "do-not-carry-this-rule",
	}
	sourceFeed.WithCategoryID(sourceCategoryID)
	sourceFeed.Entries = model.Entries{
		&model.Entry{Hash: "hash-1", URL: "https://example.org/1", Title: "First entry", Date: testEntryDate(1), Content: "content 1"},
		&model.Entry{Hash: "hash-2", URL: "https://example.org/2", Title: "Second entry", Date: testEntryDate(2), Content: "content 2"},
	}
	if err := store.CreateFeed(sourceFeed); err != nil {
		t.Fatal(err)
	}

	// A tombstone exists for the source feed: it must not be carried over,
	// since the duplicate is a fresh subscription.
	if _, err := db.Exec(
		`INSERT INTO entry_tombstones (feed_id, hash, deleted_at) VALUES ($1, 'tombstoned-hash', now())`,
		sourceFeed.ID,
	); err != nil {
		t.Fatal(err)
	}

	duplicateID, err := store.DuplicateFeed(userID, sourceFeed.ID, targetCategoryID, "Duplicate feed")
	if err != nil {
		t.Fatal(err)
	}

	duplicate, err := store.FeedByID(userID, duplicateID)
	if err != nil {
		t.Fatal(err)
	}
	if duplicate.FeedURL != sourceFeed.FeedURL {
		t.Fatalf(`Duplicate must keep the source URL, got %q`, duplicate.FeedURL)
	}
	if duplicate.Category.ID != targetCategoryID {
		t.Fatalf(`Duplicate must be in the target category, got %d`, duplicate.Category.ID)
	}
	if duplicate.EtagHeader != "" || duplicate.LastModifiedHeader != "" {
		t.Fatal("Duplicate must start without HTTP cache headers")
	}
	if duplicate.ParsingErrorCount != 0 {
		t.Fatalf(`Duplicate must start with no error count, got %d`, duplicate.ParsingErrorCount)
	}

	// Both feeds own two independent entry rows.
	sourceCount := countEntries(t, db, sourceFeed.ID)
	duplicateCount := countEntries(t, db, duplicateID)
	if sourceCount != 2 || duplicateCount != 2 {
		t.Fatalf(`Expected 2 entries on each feed, got source=%d duplicate=%d`, sourceCount, duplicateCount)
	}

	// Tombstones are not copied: the duplicate has none.
	var tombstoneCount int
	if err := db.QueryRow(`SELECT count(*) FROM entry_tombstones WHERE feed_id=$1`, duplicateID).Scan(&tombstoneCount); err != nil {
		t.Fatal(err)
	}
	if tombstoneCount != 0 {
		t.Fatalf(`Duplicate must not inherit tombstones, got %d`, tombstoneCount)
	}

	// Mark every entry of the source feed as read: the duplicate unread
	// counters must remain untouched.
	if _, err := db.Exec(`UPDATE entries SET status='read' WHERE feed_id=$1`, sourceFeed.ID); err != nil {
		t.Fatal(err)
	}
	var sourceUnread, duplicateUnread int
	if err := db.QueryRow(`SELECT count(*) FROM entries WHERE feed_id=$1 AND status='unread'`, sourceFeed.ID).Scan(&sourceUnread); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM entries WHERE feed_id=$1 AND status='unread'`, duplicateID).Scan(&duplicateUnread); err != nil {
		t.Fatal(err)
	}
	if sourceUnread != 0 || duplicateUnread != 2 {
		t.Fatalf(`Read state must be independent: source unread=%d duplicate unread=%d`, sourceUnread, duplicateUnread)
	}

	// Deleting the source feed cascades only its own rows.
	if err := store.RemoveFeed(userID, sourceFeed.ID); err != nil {
		t.Fatal(err)
	}
	if count := countEntries(t, db, duplicateID); count != 2 {
		t.Fatalf(`Duplicate entries must survive source deletion, got %d`, count)
	}
}

func countEntries(t *testing.T, db *sql.DB, feedID int64) int {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM entries WHERE feed_id=$1`, feedID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}
