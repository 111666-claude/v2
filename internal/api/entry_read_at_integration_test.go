// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"testing"
	"time"

	miniflux "miniflux.app/v2/client"
	"miniflux.app/v2/internal/http/server/servertest"
)

// TestEntryReadAtEndpoint drives the read_at lifecycle over real HTTP calls:
// a fresh entry serializes read_at as null, the first read stamps server
// time, repeated reads preserve it, marking unread clears it, and reading
// again starts a new reading time. The read-time range filters expose the
// same value through the list endpoints.
func TestEntryReadAtEndpoint(t *testing.T) {
	t.Parallel()

	fixture := servertest.NewFeedFixture(t)

	client, _ := newRegularUser(t)
	feedID := fixture.Subscribe(t, client)

	entries := servertest.FeedEntries(t, client, feedID)
	entryID := entries[0].ID

	// Fresh entries were never read: the JSON field must be present and null.
	entry, err := client.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if entry.ReadAt != nil {
		t.Fatalf("Fresh entry must serialize read_at as null, got %v", entry.ReadAt)
	}

	// First unread -> read transition stamps the server time.
	before := time.Now().Add(-time.Second)
	if err := client.UpdateEntries([]int64{entryID}, miniflux.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	after := time.Now().Add(time.Second)

	entry, err = client.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if entry.Status != miniflux.EntryStatusRead || entry.ReadAt == nil {
		t.Fatalf("First read must set status=read and stamp read_at, got status=%q read_at=%v", entry.Status, entry.ReadAt)
	}
	firstRead := *entry.ReadAt
	if firstRead.Before(before) || firstRead.After(after) {
		t.Fatalf("read_at %v must be within [%v, %v]", firstRead, before, after)
	}

	// Re-marking a read entry as read must not move the reading time.
	if err := client.UpdateEntries([]int64{entryID}, miniflux.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	entry, err = client.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if entry.ReadAt == nil || !entry.ReadAt.Equal(firstRead) {
		t.Fatalf("Repeated read must preserve read_at: got %v, want %v", entry.ReadAt, firstRead)
	}

	// Marking the entry unread clears the reading time everywhere.
	if err := client.UpdateEntries([]int64{entryID}, miniflux.EntryStatusUnread); err != nil {
		t.Fatal(err)
	}
	entry, err = client.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if entry.Status != miniflux.EntryStatusUnread || entry.ReadAt != nil {
		t.Fatalf("Unread entry must clear read_at, got status=%q read_at=%v", entry.Status, entry.ReadAt)
	}

	// Reading it again starts a new, strictly later reading time.
	time.Sleep(5 * time.Millisecond)
	if err := client.UpdateEntries([]int64{entryID}, miniflux.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	entry, err = client.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if entry.ReadAt == nil {
		t.Fatal("Second read must stamp read_at again")
	}
	if !entry.ReadAt.After(firstRead) {
		t.Fatalf("Second read_at %v must be after the first one %v", entry.ReadAt, firstRead)
	}
	secondRead := *entry.ReadAt

	// The list endpoint serializes the same nullable field and the range
	// filters find the entry through its reading time, with exclusive bounds.
	list, err := client.FeedEntries(feedID, &miniflux.Filter{
		Status:     miniflux.EntryStatusRead,
		ReadAfter:  firstRead.Add(-time.Hour).Unix(),
		ReadBefore: secondRead.Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, listed := range list.Entries {
		if listed.ID == entryID {
			found = true
			if listed.ReadAt == nil || !listed.ReadAt.Equal(secondRead) {
				t.Fatalf("Listed read_at %v must match %v", listed.ReadAt, secondRead)
			}
		}
	}
	if !found {
		t.Fatalf("Entry %d must appear in the read-time window %s..%s", entryID, firstRead, secondRead)
	}

	// An upper bound equal to the stamp is exclusive: nothing at or before it.
	empty, err := client.Entries(&miniflux.Filter{ReadBefore: secondRead.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	for _, listed := range empty.Entries {
		if listed.ID == entryID {
			t.Fatal("read_before must be exclusive and exclude an entry stamped exactly at the bound")
		}
	}
}

// TestEntryReadAtBatchAndStarring verifies that one batch read stamps all
// targeted unread entries, starring leaves read_at untouched, and range
// queries stay scoped to the authenticated user.
func TestEntryReadAtBatchAndStarring(t *testing.T) {
	t.Parallel()

	fixture := servertest.NewFeedFixture(t)

	client, user := newRegularUser(t)
	feedID := fixture.Subscribe(t, client)
	entries := servertest.FeedEntries(t, client, feedID)
	ids := []int64{entries[0].ID, entries[1].ID, entries[2].ID}

	before := time.Now().Add(-time.Second)
	if err := client.UpdateEntries(ids, miniflux.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	after := time.Now().Add(time.Second)

	stamps := make(map[int64]time.Time, len(ids))
	for _, id := range ids {
		entry, err := client.Entry(id)
		if err != nil {
			t.Fatal(err)
		}
		if entry.ReadAt == nil {
			t.Fatalf("Batch-read entry %d must have read_at", id)
		}
		if entry.ReadAt.Before(before) || entry.ReadAt.After(after) {
			t.Fatalf("Entry %d read_at %v outside batch window [%v, %v]", id, entry.ReadAt, before, after)
		}
		stamps[id] = *entry.ReadAt
	}

	// Starring and unstarring must never move read_at.
	if err := client.UpdateEntriesStarred(ids, true); err != nil {
		t.Fatal(err)
	}
	if err := client.UpdateEntriesStarred(ids, false); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		entry, err := client.Entry(id)
		if err != nil {
			t.Fatal(err)
		}
		if entry.ReadAt == nil || !entry.ReadAt.Equal(stamps[id]) {
			t.Fatalf("Starring must not move read_at for entry %d: got %v, want %v", id, entry.ReadAt, stamps[id])
		}
	}

	// Another user must not see these reading times: every entry they query
	// belongs to their own (empty) scope.
	otherClient, _ := newRegularUser(t)
	otherList, err := otherClient.Entries(&miniflux.Filter{
		ReadAfter: before.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range otherList.Entries {
		if entry.UserID == user.ID {
			t.Fatalf("User %d entry %d leaked into another user's read-time query", user.ID, entry.ID)
		}
	}
}
