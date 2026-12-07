// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package related ranks entries that discuss the same topic as a source
// entry.
//
// The ranking signal is a deterministic lexical similarity computed from the
// entry title and its available tags only: entry content is never read. A
// publication-time decay multiplies the similarity, and equal final scores are
// broken by ascending entry ID, so the ordering is a total order that is
// identical for identical inputs regardless of map iteration or input order.
package related // import "miniflux.app/v2/internal/related"

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
)

const (
	// DefaultLimit is the default number of related entries returned by the API.
	DefaultLimit = 10

	// MaxLimit is the largest accepted result limit.
	MaxLimit = 100

	// CandidateLimit is the hard upper bound on candidate rows the storage
	// layer may load before scoring. The SQL query applies it with LIMIT so a
	// related request never scans the whole entries table and never reads
	// entry bodies.
	CandidateLimit = 500

	// titleTermWeight is the weight of a content term coming from a title.
	titleTermWeight = 1.0

	// tagTermWeight is the weight of a term coming from a tag. Tags are
	// explicit topic labels, so they weigh more than title words.
	tagTermWeight = 2.0

	// DecayHalfLife is the age at which the time-decay multiplier reaches 0.5.
	DecayHalfLife = 180 * 24 * time.Hour
)

// stopWords is a small English stop-word list applied to title terms only.
// Tags are curated labels and are never filtered.
var stopWords = map[string]struct{}{
	"a": {}, "an": {}, "the": {}, "and": {}, "or": {}, "but": {},
	"of": {}, "to": {}, "in": {}, "on": {}, "at": {}, "for": {},
	"with": {}, "from": {}, "by": {}, "as": {}, "is": {}, "are": {},
	"was": {}, "were": {}, "be": {}, "been": {}, "being": {},
	"how": {}, "what": {}, "why": {}, "when": {}, "where": {}, "who": {},
	"this": {}, "that": {}, "these": {}, "those": {}, "it": {}, "its": {},
	"your": {}, "you": {}, "we": {}, "our": {}, "they": {}, "their": {},
	"not": {}, "no": {}, "if": {}, "then": {}, "than": {}, "so": {},
	"can": {}, "will": {}, "would": {}, "should": {}, "could": {},
	"do": {}, "does": {}, "did": {}, "have": {}, "has": {}, "had": {},
}

// Document is the minimal title/tag/publication view of an entry used for
// ranking. It intentionally does not include the entry content.
type Document struct {
	ID          int64
	Title       string
	Tags        []string
	PublishedAt time.Time
}

// Term is a normalized ranking term with the weight it carries on the source
// document side.
type Term struct {
	Text   string
	Weight float64
}

// Result is a ranked candidate.
type Result struct {
	Document

	// Similarity is the weighted title/tag coverage in [0, 1], before decay.
	Similarity float64

	// Decay is the publication-time multiplier in [0, 1].
	Decay float64

	// Score is Similarity multiplied by Decay; it is the ordering key.
	Score float64
}

// Tokenize normalizes text into deterministic lowercase terms.
//
// Text is split on runs of characters that are not Unicode letters or digits.
// Each maximal run of Han ideographs additionally yields adjacent character
// bigrams so titles written without word separators (for example Chinese)
// still share matchable terms.
func Tokenize(text string) []string {
	text = strings.ToLower(text)

	var tokens []string
	var word strings.Builder
	var hanRun []rune

	flushWord := func() {
		if word.Len() > 0 {
			tokens = append(tokens, word.String())
			word.Reset()
		}
	}

	flushHan := func() {
		if len(hanRun) >= 2 {
			for i := 0; i+1 < len(hanRun); i++ {
				tokens = append(tokens, string(hanRun[i:i+2]))
			}
		}
		hanRun = hanRun[:0]
	}

	for _, r := range text {
		switch {
		case isHan(r):
			flushWord()
			hanRun = append(hanRun, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan()
			word.WriteRune(r)
		default:
			flushWord()
			flushHan()
		}
	}

	flushWord()
	flushHan()

	return tokens
}

func isHan(r rune) bool {
	return unicode.Is(unicode.Han, r)
}

// QueryTerms returns the weight-bearing ranking terms of a source document,
// sorted by term text so score accumulation is independent of map iteration.
// Title stop words are dropped; title terms carry titleTermWeight and tag
// terms carry tagTermWeight. A term appearing in both fields accumulates both
// weights.
func QueryTerms(doc Document) []Term {
	weights := make(map[string]float64)

	for _, term := range Tokenize(doc.Title) {
		if _, stopped := stopWords[term]; stopped {
			continue
		}
		weights[term] += titleTermWeight
	}

	for _, tag := range doc.Tags {
		for _, term := range Tokenize(tag) {
			weights[term] += tagTermWeight
		}
	}

	terms := make([]Term, 0, len(weights))
	for text, weight := range weights {
		terms = append(terms, Term{Text: text, Weight: weight})
	}

	slices.SortFunc(terms, func(a, b Term) int {
		return strings.Compare(a.Text, b.Text)
	})

	return terms
}

// candidateTerms returns the set of normalized terms present in a candidate's
// title and tags.
func candidateTerms(doc Document) map[string]struct{} {
	terms := make(map[string]struct{})
	for _, term := range Tokenize(doc.Title) {
		terms[term] = struct{}{}
	}
	for _, tag := range doc.Tags {
		for _, term := range Tokenize(tag) {
			terms[term] = struct{}{}
		}
	}
	return terms
}

// Decay returns the publication-time decay multiplier in [0, 1]:
//
//	decay = exp(-ln(2) * age / DecayHalfLife)
//
// An entry published in the future (clock skew or a feed date ahead of the
// server clock) is treated as age zero and gets no decay boost.
func Decay(publishedAt, now time.Time) float64 {
	age := now.Sub(publishedAt)
	if age <= 0 {
		return 1
	}
	return math.Exp(-math.Ln2 * age.Seconds() / DecayHalfLife.Seconds())
}

// Rank scores candidates against the source document and returns the positive
// matches ordered by Score descending, then ID ascending. Candidates with no
// shared title/tag term are omitted. The source itself is skipped defensively
// (the storage layer already excludes it).
func Rank(source Document, candidates []Document, now time.Time) []Result {
	queryTerms := QueryTerms(source)
	if len(queryTerms) == 0 {
		return nil
	}

	totalWeight := 0.0
	for _, term := range queryTerms {
		totalWeight += term.Weight
	}

	results := make([]Result, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.ID == source.ID {
			continue
		}

		present := candidateTerms(candidate)

		matchedWeight := 0.0
		for _, term := range queryTerms {
			if _, ok := present[term.Text]; ok {
				matchedWeight += term.Weight
			}
		}

		similarity := matchedWeight / totalWeight
		if similarity <= 0 {
			continue
		}

		decay := Decay(candidate.PublishedAt, now)
		results = append(results, Result{
			Document:   candidate,
			Similarity: similarity,
			Decay:      decay,
			Score:      similarity * decay,
		})
	}

	slices.SortFunc(results, compareResults)
	return results
}

// compareResults defines the total ordering: higher score first, then smaller
// ID first. Exact score ties therefore always resolve to a stable ID order.
func compareResults(a, b Result) int {
	if c := cmp.Compare(b.Score, a.Score); c != 0 {
		return c
	}
	return cmp.Compare(a.ID, b.ID)
}
