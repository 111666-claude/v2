// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	miniflux "miniflux.app/v2/client"
	"miniflux.app/v2/internal/http/server/servertest"
)

// TestRelatedEntriesAPI exercises the GET /v1/entries/{entryID}/related route
// end to end through the HTTP stack and the Go client. The exact ordering and
// isolation matrix (four fixed titles, two users, tied scores) is verified at
// the storage layer in internal/storage/related_entry_integration_test.go;
// this test pins the API contract: envelope, ranking order over imported
// fixtures, limit handling, authentication and user-scoped 404s.
func TestRelatedEntriesAPI(t *testing.T) {
	cfg := requireIntegrationTestConfig(t)

	fixture := servertest.NewFeedFixture(t)

	clientA, userA := cfg.newRegularUser(t)
	clientB, _ := cfg.newRegularUser(t)

	feedA := fixture.Subscribe(t, clientA)
	feedB := fixture.Subscribe(t, clientB)

	baseTime := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	tieTime := baseTime.Add(-48 * time.Hour)

	importEntry := func(client *miniflux.Client, feedID int64, externalID, title string, tags []string, publishedAt time.Time) int64 {
		t.Helper()
		entryID, err := client.ImportFeedEntry(feedID, map[string]any{
			"external_id":  externalID,
			"url":          fmt.Sprintf("https://related.example/%s", externalID),
			"title":        title,
			"tags":         tags,
			"published_at": publishedAt.Unix(),
			"status":       "read",
		})
		if err != nil {
			t.Fatalf("ImportFeedEntry(%s): %v", externalID, err)
		}
		return entryID
	}

	// Source article read by the user.
	sourceID := importEntry(clientA, feedA, "rel-api-source",
		"Miniflux Related API: Ranking Title and Tags",
		[]string{"miniflux", "related"}, baseTime)

	// Strongest match: shares the weighted miniflux/related terms plus
	// ranking/tags.
	strongID := importEntry(clientA, feedA, "rel-api-strong",
		"Miniflux Related Ranking for Titles and Tags",
		[]string{"miniflux", "related"}, baseTime.Add(24*time.Hour))

	// Exact-score tie group: identical title, tags and publication instant;
	// distinct external IDs keep both rows importable. The stable ID tiebreak
	// must return the smaller (earlier imported) ID first.
	tieOneID := importEntry(clientA, feedA, "rel-api-tie-1",
		"Miniflux Related Tie Group Article",
		[]string{"miniflux", "related"}, tieTime)
	tieTwoID := importEntry(clientA, feedA, "rel-api-tie-2",
		"Miniflux Related Tie Group Article",
		[]string{"miniflux", "related"}, tieTime)

	// No lexical overlap with the source: must not be returned.
	weakID := importEntry(clientA, feedA, "rel-api-weak",
		"RSS Subscription Notes",
		[]string{"rss"}, baseTime.Add(-10*24*time.Hour))

	// User B owns a clone of the strong article; user A must never see it and
	// must not be able to use it as the related source.
	bStrongID := importEntry(clientB, feedB, "rel-api-b-strong",
		"Miniflux Related Ranking for Titles and Tags",
		[]string{"miniflux", "related"}, baseTime.Add(24*time.Hour))

	result, err := clientA.RelatedEntries(sourceID, 0)
	if err != nil {
		t.Fatalf("client.RelatedEntries: %v", err)
	}

	wantOrder := []int64{strongID, tieOneID, tieTwoID}
	if result.Total != len(result.Entries) || result.Total != len(wantOrder) {
		t.Fatalf("unexpected envelope: total=%d entries=%d, want %d", result.Total, len(result.Entries), len(wantOrder))
	}

	gotOrder := make([]int64, 0, len(result.Entries))
	for _, entry := range result.Entries {
		gotOrder = append(gotOrder, entry.ID)
		if entry.UserID != userA.ID {
			t.Fatalf("returned entry %d belongs to user %d, want %d", entry.ID, entry.UserID, userA.ID)
		}
	}

	if fmt.Sprint(gotOrder) != fmt.Sprint(wantOrder) {
		t.Fatalf("related order = %v, want %v", gotOrder, wantOrder)
	}

	// The tie group is ordered by ascending stable ID even though the rows
	// were inserted through the API with server-assigned IDs.
	if indexOf(gotOrder, tieOneID) > indexOf(gotOrder, tieTwoID) {
		t.Fatalf("tie group not ordered by ID: %v", gotOrder)
	}

	// Source, unrelated and other-user articles are all absent.
	for _, excluded := range []int64{sourceID, weakID, bStrongID} {
		if indexOf(gotOrder, excluded) >= 0 {
			t.Fatalf("entry %d must not appear in related results %v", excluded, gotOrder)
		}
	}

	// Limit is honored and keeps the ranking order.
	limited, err := clientA.RelatedEntries(sourceID, 1)
	if err != nil {
		t.Fatalf("RelatedEntries(limit=1): %v", err)
	}
	if len(limited.Entries) != 1 || limited.Entries[0].ID != strongID {
		t.Fatalf("limit=1 result = %v, want only [%d]", limited.Entries, strongID)
	}

	limitedTwo, err := clientA.RelatedEntries(sourceID, 2)
	if err != nil {
		t.Fatalf("RelatedEntries(limit=2): %v", err)
	}
	if ids := entryIDs(limitedTwo.Entries); fmt.Sprint(ids) != fmt.Sprint([]int64{strongID, tieOneID}) {
		t.Fatalf("limit=2 order = %v, want [%d %d]", ids, strongID, tieOneID)
	}

	// Unknown source -> 404 mapped to the client sentinel.
	if _, err := clientA.RelatedEntries(999_999_999, 0); !errors.Is(err, miniflux.ErrNotFound) {
		t.Fatalf("unknown source error = %v, want miniflux.ErrNotFound", err)
	}

	// Another user's entry as source -> 404 (user-scoped lookup).
	if _, err := clientA.RelatedEntries(bStrongID, 0); !errors.Is(err, miniflux.ErrNotFound) {
		t.Fatalf("cross-user source error = %v, want miniflux.ErrNotFound", err)
	}

	// The route requires authentication.
	resp, err := http.Get(cfg.testBaseURL + "/v1/entries/" + strconv.FormatInt(sourceID, 10) + "/related")
	if err != nil {
		t.Fatalf("unauthenticated request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want %d", resp.StatusCode, http.StatusUnauthorized)
	}
}

func indexOf(ids []int64, want int64) int {
	for i, id := range ids {
		if id == want {
			return i
		}
	}
	return -1
}

func entryIDs(entries miniflux.Entries) []int64 {
	ids := make([]int64, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	return ids
}
