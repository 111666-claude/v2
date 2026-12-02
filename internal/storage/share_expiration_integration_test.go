// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"slices"
	"testing"
	"time"

	"miniflux.app/v2/internal/clock"
)

// fixedShareTime is the reference "now" used by the share expiration tests.
var fixedShareTime = time.Date(2026, time.December, 2, 12, 0, 0, 0, time.UTC)

// newShareTestStorage returns a storage backed by temporary tables, with two
// entries that have the same title for two different users, and a fixed clock.
func newShareTestStorage(t *testing.T) (*Storage, *clock.Fixed) {
	t.Helper()

	db := openTestDatabase(t)
	db.SetMaxOpenConns(1)
	_, err := db.Exec(`
		SET TIME ZONE 'UTC';
		CREATE TEMP TABLE users (LIKE users INCLUDING DEFAULTS);
		CREATE TEMP TABLE categories (LIKE categories INCLUDING DEFAULTS);
		CREATE TEMP TABLE feeds (LIKE feeds INCLUDING DEFAULTS);
		CREATE TEMP TABLE entries (LIKE entries INCLUDING DEFAULTS);

		INSERT INTO users (id, username) VALUES (1, 'share-user'), (2, 'other-share-user');
		INSERT INTO categories (id, user_id, title) VALUES (1, 1, 'Category'), (2, 2, 'Category');
		INSERT INTO feeds (id, user_id, category_id, title, feed_url, site_url) VALUES
			(1, 1, 1, 'Feed', 'https://example.org/feed-1', 'https://example.org'),
			(2, 2, 2, 'Feed', 'https://example.org/feed-2', 'https://example.org');
		INSERT INTO entries (id, user_id, feed_id, hash, title, url, comments_url, author, content, status,
			language, published_at, created_at, changed_at, document_vectors, tags) VALUES
			(1, 1, 1, '1', 'Same title', 'https://example.org/1', '', '', 'content', 'unread',
				'', '2025-01-01', '2025-01-01', '2025-01-01', to_tsvector('content'), ARRAY[]::text[]),
			(2, 2, 2, '2', 'Same title', 'https://example.org/2', '', '', 'content', 'unread',
				'', '2025-01-01', '2025-01-01', '2025-01-01', to_tsvector('content'), ARRAY[]::text[]);
	`)
	if err != nil {
		t.Fatal(err)
	}

	store := NewStorage(db)
	fixed := clock.NewFixed(fixedShareTime)
	store.SetClock(fixed)
	return store, fixed
}

func shareByCode(t *testing.T, store *Storage, code string) *string {
	t.Helper()

	entry, err := store.NewAnonymousQueryBuilder().
		WithActiveShareCode(code, store.Now()).
		GetEntry()
	if err != nil {
		t.Fatal(err)
	}
	if entry == nil {
		return nil
	}
	return &entry.Title
}

func activeShareIDs(t *testing.T, store *Storage, userID int64) []int64 {
	t.Helper()

	entries, err := store.NewEntryQueryBuilder(userID).
		WithActiveShare(store.Now()).
		WithSorting("id", "asc").
		GetEntries()
	if err != nil {
		t.Fatal(err)
	}

	ids := make([]int64, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	return ids
}

func TestShareExpirationLifecycle(t *testing.T) {
	store, fixed := newShareTestStorage(t)
	expiresAt := fixedShareTime.Add(24 * time.Hour)

	code, actualExpiresAt, created, err := store.EntryShareCodeWithExpiration(1, 1, &expiresAt)
	if err != nil {
		t.Fatal(err)
	}
	if !created || code == "" {
		t.Fatalf("Expected a newly created share code, got created=%t code=%q", created, code)
	}
	if actualExpiresAt == nil || !actualExpiresAt.Equal(expiresAt) {
		t.Fatalf("Expected expiration %v, got %v", expiresAt, actualExpiresAt)
	}

	// Before expiration, the link is reachable and listed.
	if got := shareByCode(t, store, code); got == nil || *got != "Same title" {
		t.Fatalf("Expected the share link to be reachable before expiration, got %v", got)
	}
	if ids := activeShareIDs(t, store, 1); !slices.Equal(ids, []int64{1}) {
		t.Fatalf("Expected the entry to be listed as shared, got %v", ids)
	}

	// One second before expiration, the link is still valid.
	fixed.Set(expiresAt.Add(-time.Second))
	if got := shareByCode(t, store, code); got == nil {
		t.Fatal("Expected the share link to be reachable one second before expiration")
	}
	if ids := activeShareIDs(t, store, 1); !slices.Equal(ids, []int64{1}) {
		t.Fatalf("Expected the entry to be listed one second before expiration, got %v", ids)
	}

	// At the expiration instant, the link is no longer reachable or listed.
	fixed.Set(expiresAt)
	if got := shareByCode(t, store, code); got != nil {
		t.Fatalf("Expected the share link to be unreachable at the expiration instant, got %q", *got)
	}
	if ids := activeShareIDs(t, store, 1); len(ids) != 0 {
		t.Fatalf("Expected no shared entry at the expiration instant, got %v", ids)
	}

	// After expiration, the link stays unreachable.
	fixed.Set(expiresAt.Add(time.Hour))
	if got := shareByCode(t, store, code); got != nil {
		t.Fatalf("Expected the share link to be unreachable after expiration, got %q", *got)
	}
}

func TestShareRenewalKeepsTheCodeAndExtendsExpiration(t *testing.T) {
	store, fixed := newShareTestStorage(t)
	firstExpiration := fixedShareTime.Add(24 * time.Hour)

	code, _, _, err := store.EntryShareCodeWithExpiration(1, 1, &firstExpiration)
	if err != nil {
		t.Fatal(err)
	}

	// Renewing while the link is still valid keeps the same code.
	secondExpiration := fixedShareTime.Add(48 * time.Hour)
	renewedCode, renewedExpiration, created, err := store.EntryShareCodeWithExpiration(1, 1, &secondExpiration)
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("Renewing an existing share link should not create a new code")
	}
	if renewedCode != code {
		t.Fatalf("Expected the share code to be kept on renewal, got %q instead of %q", renewedCode, code)
	}
	if renewedExpiration == nil || !renewedExpiration.Equal(secondExpiration) {
		t.Fatalf("Expected the renewal to set expiration %v, got %v", secondExpiration, renewedExpiration)
	}

	// The link is still reachable after the first expiration, thanks to the renewal.
	fixed.Set(firstExpiration.Add(time.Hour))
	if got := shareByCode(t, store, code); got == nil {
		t.Fatal("Expected the renewed share link to be reachable past the first expiration")
	}
}

func TestExpiredShareCodeIsNotRevivedBySharingAgain(t *testing.T) {
	store, fixed := newShareTestStorage(t)
	expiresAt := fixedShareTime.Add(time.Hour)

	oldCode, _, _, err := store.EntryShareCodeWithExpiration(1, 1, &expiresAt)
	if err != nil {
		t.Fatal(err)
	}

	fixed.Set(expiresAt.Add(time.Minute))

	// Sharing again without an expiration must issue a new code, not revive the old one.
	newCode, newExpiration, created, err := store.EntryShareCodeWithExpiration(1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("Sharing an entry whose link expired should create a new share code")
	}
	if newCode == oldCode {
		t.Fatalf("Expected a new share code, got the expired one %q", oldCode)
	}
	if newExpiration != nil {
		t.Fatalf("Expected the new share link to never expire, got %v", newExpiration)
	}

	if got := shareByCode(t, store, oldCode); got != nil {
		t.Fatalf("The expired share code must stay dead, got %q", *got)
	}
	if got := shareByCode(t, store, newCode); got == nil {
		t.Fatal("Expected the new share link to be reachable")
	}

	// Sharing again with a new expiration after expiration also issues a new code.
	thirdExpiration := fixedShareTime.Add(72 * time.Hour)
	renewedCode, _, created, err := store.EntryShareCodeWithExpiration(1, 1, &thirdExpiration)
	if err != nil {
		t.Fatal(err)
	}
	if created || renewedCode != newCode {
		t.Fatalf("The new, still valid share link should be kept unchanged, got created=%t code=%q", created, renewedCode)
	}
}

func TestUnsharedShareCodeStaysDead(t *testing.T) {
	store, _ := newShareTestStorage(t)
	expiresAt := fixedShareTime.Add(24 * time.Hour)

	oldCode, _, _, err := store.EntryShareCodeWithExpiration(1, 1, &expiresAt)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.UnshareEntry(1, 1); err != nil {
		t.Fatal(err)
	}

	if got := shareByCode(t, store, oldCode); got != nil {
		t.Fatalf("A revoked share code must not be reachable, got %q", *got)
	}
	if ids := activeShareIDs(t, store, 1); len(ids) != 0 {
		t.Fatalf("A revoked entry must not be listed as shared, got %v", ids)
	}

	// Sharing again after revocation issues a new code, and the old one stays dead.
	newCode, newExpiration, created, err := store.EntryShareCodeWithExpiration(1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !created || newCode == oldCode {
		t.Fatalf("Expected a new share code after revocation, got created=%t code=%q", created, newCode)
	}
	if newExpiration != nil {
		t.Fatalf("Revoking must clear the expiration, got %v", newExpiration)
	}
	if got := shareByCode(t, store, oldCode); got != nil {
		t.Fatalf("The old share code must stay dead after re-sharing, got %q", *got)
	}
	if got := shareByCode(t, store, newCode); got == nil {
		t.Fatal("Expected the new share link to be reachable")
	}
}

func TestLegacyShareWithoutExpirationStaysValid(t *testing.T) {
	store, fixed := newShareTestStorage(t)

	// Simulate a share link created before the expiration feature existed.
	if _, err := store.db.Exec(`UPDATE entries SET share_code = 'legacy-code' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}

	fixed.Set(fixedShareTime.AddDate(10, 0, 0))

	if got := shareByCode(t, store, "legacy-code"); got == nil {
		t.Fatal("A share link without expiration must stay reachable forever")
	}
	if ids := activeShareIDs(t, store, 1); !slices.Equal(ids, []int64{1}) {
		t.Fatalf("A share link without expiration must stay listed, got %v", ids)
	}

	// Renewing it with an expiration keeps the legacy code.
	expiresAt := fixedShareTime.AddDate(10, 0, 1)
	code, _, created, err := store.EntryShareCodeWithExpiration(1, 1, &expiresAt)
	if err != nil {
		t.Fatal(err)
	}
	if created || code != "legacy-code" {
		t.Fatalf("Renewing a legacy link should keep its code, got created=%t code=%q", created, code)
	}
}

func TestShareExpirationIsScopedToOneUser(t *testing.T) {
	store, fixed := newShareTestStorage(t)
	expiresAt := fixedShareTime.Add(time.Hour)

	// Both users share an entry with the same title.
	userOneCode, _, _, err := store.EntryShareCodeWithExpiration(1, 1, &expiresAt)
	if err != nil {
		t.Fatal(err)
	}
	userTwoCode, _, _, err := store.EntryShareCodeWithExpiration(2, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if userOneCode == userTwoCode {
		t.Fatal("Share codes must be unique across users")
	}

	// Expiring user one's link must not affect user two's link.
	fixed.Set(expiresAt.Add(time.Minute))
	if got := shareByCode(t, store, userOneCode); got != nil {
		t.Fatalf("User one's expired link must be unreachable, got %q", *got)
	}
	if got := shareByCode(t, store, userTwoCode); got == nil {
		t.Fatal("User two's share link must stay reachable")
	}

	if ids := activeShareIDs(t, store, 1); len(ids) != 0 {
		t.Fatalf("User one must have no active share, got %v", ids)
	}
	if ids := activeShareIDs(t, store, 2); !slices.Equal(ids, []int64{2}) {
		t.Fatalf("User two must keep its active share, got %v", ids)
	}

	// Sharing one user's entry must not touch the other user's entry.
	if _, _, _, err := store.EntryShareCodeWithExpiration(1, 2, nil); err != ErrEntryNotFound {
		t.Fatalf("Sharing another user's entry should fail, got %v", err)
	}
	if err := store.UnshareEntry(1, 2); err != ErrEntryNotFound {
		t.Fatalf("Unsharing another user's entry should fail, got %v", err)
	}
}
