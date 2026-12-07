// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"

	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/related"
)

// Fixed titles used by the related-entries verification scenario. They form a
// relevance ladder around the Miniflux article read by the user.
const (
	relatedFixedSourceTitle  = "Miniflux Tutorial: Self-Hosted RSS Reader with Go"
	relatedFixedStrongTitle  = "Miniflux RSS Reader Guide: Self-Hosted Feeds"
	relatedFixedMediumTitle  = "Building an RSS Reader with Go"
	relatedFixedWeakTitle    = "How to Read RSS Feeds Efficiently"
	relatedTieTitlePartOne   = "Miniflux RSS Reader Notes: Part One"
	relatedTieTitlePartTwo   = "Miniflux RSS Reader Notes: Part Two"
	relatedTieTitlePartThree = "Miniflux RSS Reader Notes: Part Three"
)

var (
	relatedSourceTags        = pq.StringArray{"miniflux", "rss", "self-hosted"}
	relatedStrongTags        = pq.StringArray{"miniflux", "rss", "self-hosted"}
	relatedMediumTags        = pq.StringArray{"rss", "golang"}
	relatedWeakTags          = pq.StringArray{"rss", "productivity"}
	relatedTieTags           = pq.StringArray{"miniflux", "rss"}
	relatedSourcePublishedAt = time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	relatedStrongPublishedAt = time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	relatedMediumPublishedAt = time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC)
	relatedWeakPublishedAt   = time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
	relatedTiePublishedAt    = time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
)

// newRelatedEntryTestStorage creates the same temporary schema subset as the
// entry query builder tests and seeds two users with one feed each. The
// temporary tables shadow the real tables on the single test connection.
func newRelatedEntryTestStorage(t *testing.T) *Storage {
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

	// Keep temporary tables on the same connection.
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
		SET TIME ZONE 'UTC';
		CREATE TEMP TABLE users (LIKE users INCLUDING DEFAULTS);
		CREATE TEMP TABLE categories (LIKE categories INCLUDING DEFAULTS);
		CREATE TEMP TABLE feeds (LIKE feeds INCLUDING DEFAULTS);
		CREATE TEMP TABLE entries (LIKE entries INCLUDING DEFAULTS);
		CREATE TEMP TABLE feed_icons (LIKE feed_icons INCLUDING DEFAULTS);
		CREATE TEMP TABLE icons (LIKE icons INCLUDING DEFAULTS);

		INSERT INTO users (id, username) VALUES
			(1, 'related-alice'),
			(2, 'related-bob');

		INSERT INTO categories (id, user_id, title, hide_globally) VALUES
			(10, 1, 'Alice Tech', false),
			(20, 2, 'Bob Tech', false);

		INSERT INTO feeds (id, user_id, category_id, title, feed_url, site_url, hide_globally) VALUES
			(11, 1, 10, 'Alice Miniflux Feed', 'https://example.org/alice-feed', 'https://example.org', false),
			(21, 2, 20, 'Bob Miniflux Feed', 'https://example.org/bob-feed', 'https://example.org', false);
	`)
	if err != nil {
		t.Fatal(err)
	}

	return NewStorage(db)
}

// seedRelatedMatrix inserts the verification fixture: four fixed-title
// articles for user 1 (the source plus a strong/medium/weak ladder), a group
// of three exact-score ties, two removed rows that must be excluded, and a
// parallel set for user 2 that must never leak into user 1's results.
func seedRelatedMatrix(t *testing.T, store *Storage) {
	t.Helper()

	insert := `
		INSERT INTO entries
			(id, user_id, feed_id, hash, title, url, author, content, status, starred,
			 published_at, created_at, changed_at, document_vectors, tags)
		VALUES
			-- User 1: the article being read (id 100) and the four fixed titles.
			(100, 1, 11, 'rel-100', $1, 'https://example.org/100', 'Alice', 'source body', 'read', false,
			 $2, $2, $2, to_tsvector('english', $1), $3),
			(101, 1, 11, 'rel-101', $4, 'https://example.org/101', 'Alice', 'strong body', 'unread', false,
			 $5, $5, $5, to_tsvector('english', $4), $6),
			(102, 1, 11, 'rel-102', $7, 'https://example.org/102', 'Alice', 'medium body', 'unread', false,
			 $8, $8, $8, to_tsvector('english', $7), $9),
			(103, 1, 11, 'rel-103', $10, 'https://example.org/103', 'Alice', 'weak body', 'unread', false,
			 $11, $11, $11, to_tsvector('english', $10), $12),

			-- User 1: tied-score group (same terms, tags and publication instant).
			(201, 1, 11, 'rel-201', $13, 'https://example.org/201', 'Alice', 'tie one body', 'unread', false,
			 $14, $14, $14, to_tsvector('english', $13), $15),
			(202, 1, 11, 'rel-202', $16, 'https://example.org/202', 'Alice', 'tie two body', 'unread', false,
			 $14, $14, $14, to_tsvector('english', $16), $15),
			(203, 1, 11, 'rel-203', $17, 'https://example.org/203', 'Alice', 'tie three body', 'unread', false,
			 $14, $14, $14, to_tsvector('english', $17), $15),

			-- User 1: deleted (legacy removed status) look-alikes. They would
			-- rank at the top without the status exclusion.
			(401, 1, 11, 'rel-401', $4, 'https://example.org/401', 'Alice', 'deleted strong body', 'removed', false,
			 $5, $5, $5, to_tsvector('english', $4), $6),
			(402, 1, 11, 'rel-402', $1, 'https://example.org/402', 'Alice', 'deleted source copy', 'removed', false,
			 $2, $2, $2, to_tsvector('english', $1), $3),

			-- User 2: parallel articles with identical titles/tags. Scope
			-- filters must keep all of them out of user 1's results.
			(300, 2, 21, 'rel-300', $1, 'https://example.org/300', 'Bob', 'bob source body', 'read', false,
			 $2, $2, $2, to_tsvector('english', $1), $3),
			(301, 2, 21, 'rel-301', $4, 'https://example.org/301', 'Bob', 'bob strong body', 'unread', false,
			 $5, $5, $5, to_tsvector('english', $4), $6),
			(302, 2, 21, 'rel-302', $13, 'https://example.org/302', 'Bob', 'bob tie body', 'unread', false,
			 $14, $14, $14, to_tsvector('english', $13), $15)
	`

	_, err := store.db.Exec(insert,
		relatedFixedSourceTitle, relatedSourcePublishedAt, relatedSourceTags,
		relatedFixedStrongTitle, relatedStrongPublishedAt, relatedStrongTags,
		relatedFixedMediumTitle, relatedMediumPublishedAt, relatedMediumTags,
		relatedFixedWeakTitle, relatedWeakPublishedAt, relatedWeakTags,
		relatedTieTitlePartOne, relatedTiePublishedAt, relatedTieTags,
		relatedTieTitlePartTwo,
		relatedTieTitlePartThree,
	)
	if err != nil {
		t.Fatalf("seed related matrix: %v", err)
	}
}

func relatedEntryIDs(entries model.Entries) []int64 {
	ids := make([]int64, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	return ids
}

// TestRelatedEntriesOrderAndIsolation verifies the prescribed scenario: the
// four fixed titles order by similarity with decay, the equal-score group
// resolves to ascending IDs, and the current/deleted/other-user rows are
// excluded.
func TestRelatedEntriesOrderAndIsolation(t *testing.T) {
	store := newRelatedEntryTestStorage(t)
	seedRelatedMatrix(t, store)

	entries, err := store.RelatedEntries(1, 100, 0)
	if err != nil {
		t.Fatalf("RelatedEntries returned error: %v", err)
	}

	gotIDs := make([]int64, 0, len(entries))
	gotTitles := make([]string, 0, len(entries))
	for _, entry := range entries {
		gotIDs = append(gotIDs, entry.ID)
		gotTitles = append(gotTitles, entry.Title)
	}

	wantIDs := []int64{101, 201, 202, 203, 102, 103}
	if fmt.Sprint(gotIDs) != fmt.Sprint(wantIDs) {
		t.Fatalf("RelatedEntries order = %v (%v), want %v", gotIDs, gotTitles, wantIDs)
	}

	// Every returned row must belong to the requesting user and be alive.
	for _, entry := range entries {
		if entry.UserID != 1 {
			t.Fatalf("entry %d belongs to user %d, expected user 1", entry.ID, entry.UserID)
		}
		if entry.Status == "removed" {
			t.Fatalf("removed entry %d leaked into related results", entry.ID)
		}
	}

	// Explicit exclusion checks for the rows the ordering cannot show by ID.
	for _, excluded := range []int64{100, 401, 402, 300, 301, 302} {
		for _, id := range gotIDs {
			if id == excluded {
				t.Fatalf("entry %d must be excluded from user 1's related results", excluded)
			}
		}
	}

	// The four fixed titles plus the tie group must appear in the ladder
	// order predicted by the deterministic scorer.
	wantTitleOrder := []string{
		relatedFixedStrongTitle,
		relatedTieTitlePartOne,
		relatedTieTitlePartTwo,
		relatedTieTitlePartThree,
		relatedFixedMediumTitle,
		relatedFixedWeakTitle,
	}
	if fmt.Sprint(gotTitles) != fmt.Sprint(wantTitleOrder) {
		t.Fatalf("title order = %v, want %v", gotTitles, wantTitleOrder)
	}

	// Tags are hydrated through the entry query builder.
	for _, entry := range entries {
		if entry.ID == 101 && !equalStringSlices(entry.Tags, []string(relatedStrongTags)) {
			t.Fatalf("entry 101 tags = %v, want %v", entry.Tags, relatedStrongTags)
		}
	}
}

func TestRelatedEntriesUserScopeAndMissingSource(t *testing.T) {
	store := newRelatedEntryTestStorage(t)
	seedRelatedMatrix(t, store)

	// Requesting user 1's source through user 2 must look like a missing
	// entry: nil result and no error (the handler maps that to 404).
	entries, err := store.RelatedEntries(2, 100, 0)
	if err != nil {
		t.Fatalf("cross-user RelatedEntries returned error: %v", err)
	}
	if entries != nil {
		t.Fatalf("cross-user source returned %v, want nil", entries)
	}

	// Unknown entry ID.
	entries, err = store.RelatedEntries(1, 999999, 0)
	if err != nil {
		t.Fatalf("unknown source RelatedEntries returned error: %v", err)
	}
	if entries != nil {
		t.Fatalf("unknown source returned %v, want nil", entries)
	}

	// User 2 has their own parallel ranking over their own articles.
	bobEntries, err := store.RelatedEntries(2, 300, 0)
	if err != nil {
		t.Fatalf("Bob RelatedEntries returned error: %v", err)
	}
	var bobIDs []int64
	for _, entry := range bobEntries {
		bobIDs = append(bobIDs, entry.ID)
	}
	if want := []int64{301, 302}; fmt.Sprint(bobIDs) != fmt.Sprint(want) {
		t.Fatalf("Bob related order = %v, want %v", bobIDs, want)
	}
}

func TestRelatedEntriesLimit(t *testing.T) {
	store := newRelatedEntryTestStorage(t)
	seedRelatedMatrix(t, store)

	cases := []struct {
		name  string
		limit int
		want  []int64
	}{
		{"default when zero", 0, []int64{101, 201, 202, 203, 102, 103}},
		{"one", 1, []int64{101}},
		{"two cuts the tie group after its first member", 2, []int64{101, 201}},
		{"large limit is clamped to MaxLimit", 100000, []int64{101, 201, 202, 203, 102, 103}},
		{"negative falls back to default", -5, []int64{101, 201, 202, 203, 102, 103}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entries, err := store.RelatedEntries(1, 100, tc.limit)
			if err != nil {
				t.Fatalf("RelatedEntries(%d) error: %v", tc.limit, err)
			}
			ids := relatedEntryIDs(entries)
			if fmt.Sprint(ids) != fmt.Sprint(tc.want) {
				t.Fatalf("limit=%d order = %v, want %v", tc.limit, ids, tc.want)
			}
			if len(ids) > related.MaxLimit {
				t.Fatalf("returned %d entries exceeds MaxLimit %d", len(ids), related.MaxLimit)
			}
		})
	}
}

// TestFetchRelatedCandidatesAppliesCandidateCap inserts more matching rows
// than CandidateLimit and proves the SQL query returns at most the cap,
// choosing the deterministic newest window.
func TestFetchRelatedCandidatesAppliesCandidateCap(t *testing.T) {
	store := newRelatedEntryTestStorage(t)

	source := &related.Document{
		ID:          100,
		Title:       relatedFixedSourceTitle,
		Tags:        []string(relatedSourceTags),
		PublishedAt: relatedSourcePublishedAt,
	}

	const extra = related.CandidateLimit + 20
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	var query strings.Builder
	query.WriteString(`INSERT INTO entries
		(id, user_id, feed_id, hash, title, url, content, status, published_at, created_at, changed_at, document_vectors, tags)
		VALUES `)

	args := make([]any, 0, extra*6)
	for i := 0; i < extra; i++ {
		id := int64(5000 + i)
		title := fmt.Sprintf("Miniflux cap candidate %d", i)
		url := fmt.Sprintf("https://example.org/cap-%d", i)
		publishedAt := baseTime.Add(time.Duration(i) * time.Minute)
		base := len(args) // number of args already bound by previous rows; each row binds 6

		if i > 0 {
			query.WriteString(",")
		}
		// Parameter numbering is global across the statement: row i owns
		// $base+1 .. $base+6; the tsvector reuses the title parameter.
		query.WriteString(fmt.Sprintf(
			"(%d, 1, 11, $%d, $%d, $%d, 'cap body', 'unread', $%d, $%d, $%d, to_tsvector('english', $%d), ARRAY['miniflux']::text[])",
			id, base+1, base+2, base+3, base+4, base+5, base+6, base+2,
		))

		args = append(args,
			fmt.Sprintf("cap-hash-%d", i), // $base+1 hash
			title,                         // $base+2 title (also reused by tsvector)
			url,                           // $base+3 url
			publishedAt,                   // $base+4 published_at
			publishedAt,                   // $base+5 created_at
			publishedAt,                   // $base+6 changed_at
		)
	}

	if _, err := store.db.Exec(query.String(), args...); err != nil {
		t.Fatalf("seed cap candidates: %v", err)
	}

	candidates, err := store.fetchRelatedCandidates(1, source.ID, source)
	if err != nil {
		t.Fatalf("fetchRelatedCandidates error: %v", err)
	}

	if len(candidates) != related.CandidateLimit {
		t.Fatalf("candidate count = %d, want cap %d", len(candidates), related.CandidateLimit)
	}

	// Ordering is published_at DESC, id DESC: with time increasing with i,
	// the retained window is the newest CandidateLimit rows: ids 5020..5519.
	wantFirst := int64(5000 + extra - 1)                     // 5519
	wantLast := int64(5000 + extra - related.CandidateLimit) // 5020
	if candidates[0].ID != wantFirst {
		t.Fatalf("newest candidate = %d, want %d", candidates[0].ID, wantFirst)
	}
	if candidates[len(candidates)-1].ID != wantLast {
		t.Fatalf("oldest retained candidate = %d, want %d", candidates[len(candidates)-1].ID, wantLast)
	}

	for _, candidate := range candidates {
		if candidate.ID == source.ID {
			t.Fatalf("source entry %d must not be a candidate", source.ID)
		}
	}
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
