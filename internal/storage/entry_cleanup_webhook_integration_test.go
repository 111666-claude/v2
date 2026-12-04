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

// Fixed clock used by the cleanup webhook tests: all entry dates and cutoffs are
// derived from it so the scenarios never depend on the wall clock.
var cleanupTestNow = time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)

type cleanupTestEntries struct {
	userID     int64
	feedID     int64
	oldRead    int64
	oldStarred int64
	oldShared  int64
	recentRead int64
	oldUnread  int64
}

func createCleanupTestEntries(t *testing.T, db *sql.DB) *cleanupTestEntries {
	t.Helper()

	suffix := crypto.GenerateRandomStringHex(10)

	var userID, categoryID, feedID int64
	if err := db.QueryRow(`INSERT INTO users (username) VALUES ($1) RETURNING id`, "cleanup_test_user_"+suffix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(`DELETE FROM users WHERE id=$1`, userID); err != nil {
			t.Errorf(`Unable to remove user %d: %v`, userID, err)
		}
	})

	if err := db.QueryRow(`INSERT INTO categories (user_id, title) VALUES ($1, 'Cleanup') RETURNING id`, userID).Scan(&categoryID); err != nil {
		t.Fatal(err)
	}

	if err := db.QueryRow(
		`INSERT INTO feeds (user_id, category_id, title, feed_url, site_url) VALUES ($1, $2, 'Cleanup', 'https://example.org/feed.xml', 'https://example.org/') RETURNING id`,
		userID, categoryID,
	).Scan(&feedID); err != nil {
		t.Fatal(err)
	}

	oldDate := cleanupTestNow.Add(-90 * 24 * time.Hour)
	recentDate := cleanupTestNow.Add(-10 * 24 * time.Hour)

	fixture := &cleanupTestEntries{userID: userID, feedID: feedID}
	fixture.oldRead = insertCleanupTestEntry(t, db, userID, feedID, "old read", oldDate, model.EntryStatusRead, false, "")
	fixture.oldStarred = insertCleanupTestEntry(t, db, userID, feedID, "old starred", oldDate, model.EntryStatusRead, true, "")
	fixture.oldShared = insertCleanupTestEntry(t, db, userID, feedID, "old shared", oldDate, model.EntryStatusRead, false, "sharecode")
	fixture.recentRead = insertCleanupTestEntry(t, db, userID, feedID, "recent read", recentDate, model.EntryStatusRead, false, "")
	fixture.oldUnread = insertCleanupTestEntry(t, db, userID, feedID, "old unread", oldDate, model.EntryStatusUnread, false, "")
	return fixture
}

func insertCleanupTestEntry(t *testing.T, db *sql.DB, userID, feedID int64, title string, createdAt time.Time, status string, starred bool, shareCode string) int64 {
	t.Helper()

	var entryID int64
	err := db.QueryRow(`
		INSERT INTO entries (user_id, feed_id, hash, published_at, title, url, status, starred, share_code, created_at, changed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $4, $4)
		RETURNING id`,
		userID, feedID, crypto.GenerateRandomStringHex(16), createdAt, title, "https://example.org/"+title, status, starred, shareCode,
	).Scan(&entryID)
	if err != nil {
		t.Fatal(err)
	}
	return entryID
}

func entryExists(t *testing.T, db *sql.DB, entryID int64) bool {
	t.Helper()

	var exists bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM entries WHERE id=$1)`, entryID).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

func openCleanupTestStorage(t *testing.T) (*Storage, *sql.DB) {
	t.Helper()

	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("Set TEST_DATABASE_URL to a migrated PostgreSQL database to run storage integration tests")
	}

	db, err := sql.Open("postgres", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return NewStorage(db), db
}

func TestEntriesPendingCleanupWebhookSelectsOnlyUnnotifiedEligibleEntries(t *testing.T) {
	store, db := openCleanupTestStorage(t)
	fixture := createCleanupTestEntries(t, db)
	cutoff := cleanupTestNow.Add(-60 * 24 * time.Hour)

	entries, err := store.EntriesPendingCleanupWebhook(model.EntryStatusRead, cutoff, 100)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 1 {
		t.Fatalf(`Expected exactly one pending entry, got %d`, len(entries))
	}

	entry := entries[0]
	if entry.ID != fixture.oldRead {
		t.Errorf(`Expected pending entry %d, got %d`, fixture.oldRead, entry.ID)
	}
	if entry.UserID != fixture.userID {
		t.Errorf(`Expected user ID %d, got %d`, fixture.userID, entry.UserID)
	}
	if entry.Title != "old read" {
		t.Errorf(`Expected title "old read", got %q`, entry.Title)
	}
	if entry.URL != "https://example.org/old read" {
		t.Errorf(`Unexpected entry URL %q`, entry.URL)
	}

	// Starred, shared, recent and unread entries are protected.
	for _, protectedID := range []int64{fixture.oldStarred, fixture.oldShared, fixture.recentRead, fixture.oldUnread} {
		for _, entry := range entries {
			if entry.ID == protectedID {
				t.Errorf(`Entry %d must not be a cleanup candidate`, protectedID)
			}
		}
	}

	// Once marked as notified, the entry is no longer a candidate: repeated
	// cleanup runs never announce it twice.
	if err := store.MarkEntriesCleanupWebhookNotified([]int64{fixture.oldRead}, cleanupTestNow); err != nil {
		t.Fatal(err)
	}

	entries, err = store.EntriesPendingCleanupWebhook(model.EntryStatusRead, cutoff, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf(`Expected no pending entries after notification, got %d`, len(entries))
	}
}

func TestArchiveEntriesWithWebhookDeletesOnlyNotifiedEntries(t *testing.T) {
	store, db := openCleanupTestStorage(t)
	fixture := createCleanupTestEntries(t, db)
	cutoff := cleanupTestNow.Add(-60 * 24 * time.Hour)

	// Nothing has been announced yet: with the webhook required, nothing is deleted.
	deleted, err := store.ArchiveEntries(model.EntryStatusRead, cutoff, 100, true)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 0 {
		t.Fatalf(`Expected no deletion before notification, got %d`, deleted)
	}
	if !entryExists(t, db, fixture.oldRead) {
		t.Fatal(`Unnotified entry must not be deleted when the cleanup webhook is enabled`)
	}

	// After the announcement, the entry is deleted.
	if err := store.MarkEntriesCleanupWebhookNotified([]int64{fixture.oldRead}, cleanupTestNow); err != nil {
		t.Fatal(err)
	}

	deleted, err = store.ArchiveEntries(model.EntryStatusRead, cutoff, 100, true)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf(`Expected one deletion after notification, got %d`, deleted)
	}
	if entryExists(t, db, fixture.oldRead) {
		t.Error(`Notified entry must be deleted`)
	}

	// Starred, shared and recent entries are still protected.
	for _, protectedID := range []int64{fixture.oldStarred, fixture.oldShared, fixture.recentRead} {
		if !entryExists(t, db, protectedID) {
			t.Errorf(`Protected entry %d must not be deleted`, protectedID)
		}
	}

	// A tombstone prevents the deleted entry from being re-ingested.
	var tombstoneCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM entry_tombstones WHERE feed_id=$1`, fixture.feedID).Scan(&tombstoneCount); err != nil {
		t.Fatal(err)
	}
	if tombstoneCount != 1 {
		t.Errorf(`Expected one tombstone for the deleted entry, got %d`, tombstoneCount)
	}
}

func TestArchiveEntriesWithoutWebhookKeepsExistingBehavior(t *testing.T) {
	store, db := openCleanupTestStorage(t)
	fixture := createCleanupTestEntries(t, db)
	cutoff := cleanupTestNow.Add(-60 * 24 * time.Hour)

	// Without the webhook, eligible entries are deleted immediately.
	deleted, err := store.ArchiveEntries(model.EntryStatusRead, cutoff, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf(`Expected one deletion, got %d`, deleted)
	}
	if entryExists(t, db, fixture.oldRead) {
		t.Error(`Eligible entry must be deleted when the cleanup webhook is disabled`)
	}

	// Unread entries are archived by their own status/interval.
	deleted, err = store.ArchiveEntries(model.EntryStatusUnread, cutoff, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf(`Expected one unread deletion, got %d`, deleted)
	}
	if entryExists(t, db, fixture.oldUnread) {
		t.Error(`Old unread entry must be deleted by the unread cleanup`)
	}

	// Starred, shared and recent entries remain.
	for _, protectedID := range []int64{fixture.oldStarred, fixture.oldShared, fixture.recentRead} {
		if !entryExists(t, db, protectedID) {
			t.Errorf(`Protected entry %d must not be deleted`, protectedID)
		}
	}
}
