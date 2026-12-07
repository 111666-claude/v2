// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package related // import "miniflux.app/v2/internal/related"

import (
	"math"
	"testing"
	"time"
)

func TestTokenize(t *testing.T) {
	got := Tokenize("Miniflux Tutorial: Self-Hosted RSS Reader!")
	want := []string{"miniflux", "tutorial", "self", "hosted", "rss", "reader"}

	if len(got) != len(want) {
		t.Fatalf("Tokenize returned %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Tokenize[%d] = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
}

func TestTokenizeCJKBigrams(t *testing.T) {
	got := Tokenize("自建RSS阅读器")
	// "自建" and "阅读器" are Han runs of two/three characters; adjacent
	// bigrams must be emitted so untokenized CJK titles can match.
	for _, want := range []string{"自建", "阅读", "读器", "rss"} {
		found := false
		for _, term := range got {
			if term == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected CJK term %q in %v", want, got)
		}
	}
}

func TestQueryTermsWeightsAndStopWords(t *testing.T) {
	doc := Document{
		Title: "How to Use the Miniflux RSS Reader",
		Tags:  []string{"miniflux", "rss"},
	}

	terms := QueryTerms(doc)
	weights := make(map[string]float64, len(terms))
	for _, term := range terms {
		weights[term.Text] = term.Weight
	}

	// Title stop words are dropped.
	for _, stopped := range []string{"how", "to", "the"} {
		if _, ok := weights[stopped]; ok {
			t.Fatalf("stop word %q should not be a query term: %+v", stopped, terms)
		}
	}

	// A term shared by title and tags accumulates both weights.
	if got := weights["miniflux"]; got != titleTermWeight+tagTermWeight {
		t.Fatalf("miniflux weight = %v, want %v", got, titleTermWeight+tagTermWeight)
	}
	if got := weights["rss"]; got != titleTermWeight+tagTermWeight {
		t.Fatalf("rss weight = %v, want %v", got, titleTermWeight+tagTermWeight)
	}
	// Title-only content term keeps the title weight.
	if got := weights["reader"]; got != titleTermWeight {
		t.Fatalf("reader weight = %v, want %v", got, titleTermWeight)
	}
}

func TestDecay(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	if got := Decay(now, now); got != 1 {
		t.Fatalf("Decay for age zero = %v, want 1", got)
	}

	halfLifeAgo := now.Add(-DecayHalfLife)
	if got := Decay(halfLifeAgo, now); math.Abs(got-0.5) > 1e-12 {
		t.Fatalf("Decay at half life = %v, want 0.5", got)
	}

	// Future-dated entries are not boosted above 1.
	if got := Decay(now.Add(24*time.Hour), now); got != 1 {
		t.Fatalf("Decay for future publication = %v, want 1", got)
	}

	// Decay is monotonic with age.
	recent := Decay(now.Add(-24*time.Hour), now)
	older := Decay(now.Add(-365*24*time.Hour), now)
	if !(recent > older && older > 0) {
		t.Fatalf("decay not monotonic: recent=%v older=%v", recent, older)
	}
}

// fixedNow is the reference clock used by the ranking unit tests. The
// multiplicative decay has a common factor that cancels in ordering, but an
// explicit clock keeps scores exact and reproducible.
var fixedNow = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func sampleSource() Document {
	return Document{
		ID:          100,
		Title:       "Miniflux Tutorial: Self-Hosted RSS Reader with Go",
		Tags:        []string{"miniflux", "rss", "self-hosted"},
		PublishedAt: time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC),
	}
}

func TestRankOrderingAndTieBreak(t *testing.T) {
	source := sampleSource()

	// The four fixed-topic candidates form a relevance ladder. The three
	// "notes" articles cover exactly the same source terms and share the same
	// publication instant, so their final scores are bit-identical and the
	// ascending ID tiebreak must decide their order.
	candidates := []Document{
		{
			ID:          203,
			Title:       "Miniflux RSS Reader Notes: Part Three",
			Tags:        []string{"miniflux", "rss"},
			PublishedAt: time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC),
		},
		{
			ID:          103,
			Title:       "How to Read RSS Feeds Efficiently",
			Tags:        []string{"rss", "productivity"},
			PublishedAt: time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC),
		},
		{
			ID:          101,
			Title:       "Miniflux RSS Reader Guide: Self-Hosted Feeds",
			Tags:        []string{"miniflux", "rss", "self-hosted"},
			PublishedAt: time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC),
		},
		{
			ID:          201,
			Title:       "Miniflux RSS Reader Notes: Part One",
			Tags:        []string{"miniflux", "rss"},
			PublishedAt: time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC),
		},
		{
			ID:          102,
			Title:       "Building an RSS Reader with Go",
			Tags:        []string{"rss", "golang"},
			PublishedAt: time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC),
		},
		{
			ID:          202,
			Title:       "Miniflux RSS Reader Notes: Part Two",
			Tags:        []string{"miniflux", "rss"},
			PublishedAt: time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC),
		},
		// No shared term with the source: must be omitted.
		{
			ID:          999,
			Title:       "Chocolate Cake Recipe",
			Tags:        []string{"dessert", "baking"},
			PublishedAt: time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC),
		},
		// The source itself must never be returned.
		source,
	}

	results := Rank(source, candidates, fixedNow)

	wantIDs := []int64{101, 201, 202, 203, 102, 103}
	if len(results) != len(wantIDs) {
		t.Fatalf("Rank returned %d results %v, want %d IDs %v", len(results), resultIDs(results), len(wantIDs), wantIDs)
	}
	for i, want := range wantIDs {
		if results[i].ID != want {
			t.Fatalf("position %d: got ID %d (score=%.17f sim=%.4f decay=%.4f), want %d; full order: %v",
				i, results[i].ID, results[i].Score, results[i].Similarity, results[i].Decay, want, resultIDs(results))
		}
	}

	// The tied group must have exactly equal scores and similarities.
	for _, id := range []int64{201, 202, 203} {
		r := resultByID(results, id)
		if r == nil {
			t.Fatalf("tied entry %d missing", id)
		}
		first := resultByID(results, 201)
		if r.Score != first.Score || r.Similarity != first.Similarity {
			t.Fatalf("tied entry %d score/sim differs: %v vs 201 %v", id, r, first)
		}
	}

	// Scores must be strictly descending along the asserted order.
	for i := 1; i < len(results); i++ {
		if results[i-1].Score < results[i].Score {
			t.Fatalf("scores not descending at %d: %v", i, resultScores(results))
		}
	}
}

func TestRankDeterministicAcrossInputOrders(t *testing.T) {
	source := sampleSource()
	base := []Document{
		{ID: 1, Title: "Miniflux RSS Reader", Tags: []string{"miniflux", "rss"}, PublishedAt: fixedNow.Add(-48 * time.Hour)},
		{ID: 2, Title: "Miniflux RSS Reader", Tags: []string{"miniflux", "rss"}, PublishedAt: fixedNow.Add(-48 * time.Hour)},
		{ID: 3, Title: "Miniflux RSS Reader", Tags: []string{"miniflux", "rss"}, PublishedAt: fixedNow.Add(-48 * time.Hour)},
		{ID: 4, Title: "Unrelated Garden Notes", Tags: []string{"gardening"}, PublishedAt: fixedNow},
	}

	first := resultIDs(Rank(source, base, fixedNow))

	// Shuffle the input order repeatedly; the total order must not change.
	shuffled := []Document{base[3], base[1], base[0], base[2]}
	for attempt := 0; attempt < 20; attempt++ {
		got := resultIDs(Rank(source, shuffled, fixedNow))
		if !equalInt64Slice(got, first) {
			t.Fatalf("non-deterministic order: %v vs baseline %v", got, first)
		}
		shuffled[0], shuffled[1] = shuffled[1], shuffled[0]
	}

	// Identical-score group resolves to ascending IDs.
	want := []int64{1, 2, 3}
	if !equalInt64Slice(first, want) {
		t.Fatalf("tiebreak order = %v, want %v (4 should be filtered)", first, want)
	}
}

func TestRankEmptySource(t *testing.T) {
	if got := Rank(Document{ID: 1, Title: "", Tags: nil}, []Document{{ID: 2, Title: "anything"}}, fixedNow); got != nil {
		t.Fatalf("Rank with empty source = %v, want nil", got)
	}
}

func resultIDs(results []Result) []int64 {
	ids := make([]int64, len(results))
	for i, r := range results {
		ids[i] = r.ID
	}
	return ids
}

func resultScores(results []Result) []float64 {
	scores := make([]float64, len(results))
	for i, r := range results {
		scores[i] = r.Score
	}
	return scores
}

func resultByID(results []Result, id int64) *Result {
	for i := range results {
		if results[i].ID == id {
			return &results[i]
		}
	}
	return nil
}

func equalInt64Slice(a, b []int64) bool {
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
