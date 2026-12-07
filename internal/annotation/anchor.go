// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package annotation implements the relocatable text anchor used by private
// entry annotations.
//
// An anchor stores the quoted fragment together with its range in a canonical
// normalized plain-text rendering of the article, a SHA-256 checksum of the
// quote and a small amount of surrounding context. When the article body is
// fetched again, Locate tries to find the same fragment at the stored range,
// then by exact quote search and context disambiguation. An anchor that cannot
// be relocated uniquely is reported as pending confirmation instead of being
// silently attached to the wrong sentence.
package annotation // import "miniflux.app/v2/internal/annotation"

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"unicode/utf8"
)

// Annotation visibility statuses.
const (
	// StatusActive means the anchor was accurately relocated in the current
	// body and the highlight can be displayed.
	StatusActive = "active"

	// StatusPending means the anchor could not be relocated with certainty
	// after a body change; the annotation is kept but flagged for confirmation.
	StatusPending = "pending"
)

// ContextWindowRunes is the maximum number of runes stored on each side of the
// quote as disambiguation context.
const ContextWindowRunes = 48

// MinContextRunes is the minimum amount of matching surrounding text required
// to disambiguate several occurrences of the same quote.
const MinContextRunes = 6

// Errors returned by the anchor engine.
var (
	ErrEmptyQuote    = errors.New("annotation: quoted text is empty")
	ErrQuoteNotFound = errors.New("annotation: quoted text was not found in the article body")
)

// Normalize collapses every run of Unicode whitespace into a single ASCII
// space and trims the result. Coordinates and checksums are always expressed
// in this normalized form, so HTML block boundaries and formatting do not
// shift the stored range.
func Normalize(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// Checksum returns the lowercase hex SHA-256 digest of the normalized text.
func Checksum(s string) string {
	sum := sha256.Sum256([]byte(Normalize(s)))
	return hex.EncodeToString(sum[:])
}

// ContentVersion returns the version digest of an article body. Storing this
// digest with an anchor records which body version the range was captured
// against.
func ContentVersion(bodyText string) string {
	return Checksum(bodyText)
}

// Range is a byte interval [Start, End) into normalized document text.
type Range struct {
	Start int
	End   int
}

// Anchor is the relocatable selection data persisted for one annotation.
type Anchor struct {
	// Quote is the original quoted fragment as selected by the user.
	Quote string

	// Start and End are byte offsets into the normalized canonical text.
	Start int
	End   int

	// QuoteChecksum is the SHA-256 digest of the normalized quote.
	QuoteChecksum string

	// ContentVersion is the digest of the normalized body the anchor was
	// created (or last successfully relocated) against.
	ContentVersion string

	// Prefix and Suffix are the normalized text immediately surrounding the
	// quote, used to disambiguate repeated phrases after a body change.
	Prefix string
	Suffix string
}

// MatchReason explains why a Locate call reached its status.
type MatchReason string

const (
	// ReasonExact: the stored range still contains the verified quote.
	ReasonExact MatchReason = "exact"
	// ReasonRelocated: the quote was found at a new, uniquely identified range.
	ReasonRelocated MatchReason = "relocated"
	// ReasonNotFound: the quote no longer occurs in the body.
	ReasonNotFound MatchReason = "not_found"
	// ReasonAmbiguous: several occurrences remain indistinguishable.
	ReasonAmbiguous MatchReason = "ambiguous"
	// ReasonChecksum: the stored checksum does not match any candidate range.
	ReasonChecksum MatchReason = "checksum_mismatch"
	// ReasonInvalid: the anchor data is unusable (empty quote or bad range).
	ReasonInvalid MatchReason = "invalid"
)

// Location is the resolved position of an anchor in a current document.
type Location struct {
	Start  int
	End    int
	Status string
	Reason MatchReason
}

// BuildAnchor captures a new anchor from a document and a quoted selection.
//
// docText is the canonical plain-text rendering of the article (see
// PlainTextFromHTML). hintStart/hintEnd are optional client-side offsets into
// the text the client selected from; they are only used to choose among several
// identical occurrences. The returned offsets and context are authoritative
// and computed from docText.
func BuildAnchor(docText, quote string, hintStart, hintEnd int) (*Anchor, error) {
	normalizedDoc := Normalize(docText)
	normalizedQuote := Normalize(quote)
	if normalizedQuote == "" {
		return nil, ErrEmptyQuote
	}

	occurrences := FindOccurrences(normalizedDoc, normalizedQuote)
	if len(occurrences) == 0 {
		return nil, ErrQuoteNotFound
	}

	chosen := pickCreationOccurrence(normalizedDoc, occurrences, normalizedQuote, hintStart, hintEnd)

	return &Anchor{
		Quote:          quote,
		Start:          chosen.Start,
		End:            chosen.End,
		QuoteChecksum:  Checksum(normalizedQuote),
		ContentVersion: ContentVersion(normalizedDoc),
		Prefix:         ContextBefore(normalizedDoc, chosen.Start, ContextWindowRunes),
		Suffix:         ContextAfter(normalizedDoc, chosen.End, ContextWindowRunes),
	}, nil
}

// Locate resolves an existing anchor against a (possibly re-fetched) document.
// It never returns an error: an unresolvable anchor yields a pending Location
// so the caller can keep the annotation and flag it for confirmation.
func Locate(docText string, anchor Anchor) Location {
	normalizedDoc := Normalize(docText)
	normalizedQuote := Normalize(anchor.Quote)
	if normalizedQuote == "" {
		return Location{Status: StatusPending, Reason: ReasonInvalid}
	}

	expectedChecksum := anchor.QuoteChecksum
	if expectedChecksum == "" {
		expectedChecksum = Checksum(normalizedQuote)
	}
	quoteChecksumOK := expectedChecksum == Checksum(normalizedQuote)

	// Fast path: the recorded range still holds the exact, checksum-verified
	// quote. The stored coordinates pin the right occurrence even when the
	// phrase is repeated elsewhere.
	if anchor.Start >= 0 && anchor.End > anchor.Start && anchor.End <= len(normalizedDoc) {
		candidate := normalizedDoc[anchor.Start:anchor.End]
		if candidate == normalizedQuote && Checksum(candidate) == expectedChecksum {
			return Location{Start: anchor.Start, End: anchor.End, Status: StatusActive, Reason: ReasonExact}
		}
	}

	occurrences := FindOccurrences(normalizedDoc, normalizedQuote)

	// A checksum that does not correspond to the quote text cannot be verified
	// at any candidate range; treat the anchor as untrustworthy.
	if !quoteChecksumOK {
		return Location{Status: StatusPending, Reason: ReasonChecksum}
	}

	if len(occurrences) == 0 {
		return Location{Status: StatusPending, Reason: ReasonNotFound}
	}

	verified := make([]Range, 0, len(occurrences))
	for _, occ := range occurrences {
		if Checksum(normalizedDoc[occ.Start:occ.End]) == expectedChecksum {
			verified = append(verified, occ)
		}
	}
	if len(verified) == 0 {
		return Location{Status: StatusPending, Reason: ReasonChecksum}
	}

	if len(verified) == 1 {
		return Location{Start: verified[0].Start, End: verified[0].End, Status: StatusActive, Reason: ReasonRelocated}
	}

	// Several occurrences: disambiguate with the stored surrounding context
	// and, as a tie-breaker, proximity to the original offsets.
	ranked := rankCandidates(normalizedDoc, anchor, verified)

	strong := make([]candidateScore, 0, len(ranked))
	for _, candidate := range ranked {
		if candidate.strongContext {
			strong = append(strong, candidate)
		}
	}
	if len(strong) == 1 {
		return Location{Start: strong[0].Start, End: strong[0].End, Status: StatusActive, Reason: ReasonRelocated}
	}

	// No exact context hit: accept a unique best match only when its context
	// overlap is clearly stronger than every other candidate.
	best := ranked[0]
	if best.contextRunes >= MinContextRunes {
		tied := 0
		for _, candidate := range ranked {
			if candidate.contextRunes == best.contextRunes {
				tied++
			}
		}
		if tied == 1 {
			return Location{Start: best.Start, End: best.End, Status: StatusActive, Reason: ReasonRelocated}
		}
	}

	return Location{Status: StatusPending, Reason: ReasonAmbiguous}
}

// FindOccurrences returns every non-overlapping occurrence of quote in doc.
// Both strings must already be normalized.
func FindOccurrences(doc, quote string) []Range {
	if quote == "" || len(quote) > len(doc) {
		return nil
	}

	var ranges []Range
	searchFrom := 0
	for {
		relative := strings.Index(doc[searchFrom:], quote)
		if relative < 0 {
			return ranges
		}

		start := searchFrom + relative
		ranges = append(ranges, Range{Start: start, End: start + len(quote)})
		searchFrom = start + len(quote)
	}
}

// ContextBefore returns up to runeLimit runes of normalized text immediately
// before offset start.
func ContextBefore(doc string, start, runeLimit int) string {
	if start <= 0 || runeLimit <= 0 {
		return ""
	}

	cursor := start
	for written := 0; written < runeLimit && cursor > 0; written++ {
		_, size := utf8.DecodeLastRuneInString(doc[:cursor])
		if size == 0 {
			break
		}
		cursor -= size
	}
	return doc[cursor:start]
}

// ContextAfter returns up to runeLimit runes of normalized text immediately
// after offset end.
func ContextAfter(doc string, end, runeLimit int) string {
	if end >= len(doc) || runeLimit <= 0 {
		return ""
	}

	cursor := end
	for written := 0; written < runeLimit && cursor < len(doc); written++ {
		_, size := utf8.DecodeRuneInString(doc[cursor:])
		if size == 0 {
			break
		}
		cursor += size
	}
	return doc[end:cursor]
}

type candidateScore struct {
	Range
	contextRunes  int
	strongContext bool
	distance      int
}

func rankCandidates(doc string, anchor Anchor, ranges []Range) []candidateScore {
	scored := make([]candidateScore, 0, len(ranges))
	for _, r := range ranges {
		before := ContextBefore(doc, r.Start, ContextWindowRunes)
		after := ContextAfter(doc, r.End, ContextWindowRunes)

		prefixOverlap := commonSuffixRunes(anchor.Prefix, before)
		suffixOverlap := commonPrefixRunes(anchor.Suffix, after)
		contextRunes := prefixOverlap + suffixOverlap

		strong := false
		if anchor.Prefix != "" && strings.HasSuffix(doc[:r.Start], anchor.Prefix) {
			strong = true
		}
		if anchor.Suffix != "" && strings.HasPrefix(doc[r.End:], anchor.Suffix) {
			strong = true
		}

		distance := r.Start - anchor.Start
		if distance < 0 {
			distance = -distance
		}

		scored = append(scored, candidateScore{
			Range:         r,
			contextRunes:  contextRunes,
			strongContext: strong,
			distance:      distance,
		})
	}

	// Deterministic ordering: strong context first, then larger context
	// overlap, then proximity to the original offset, then position.
	for i := 1; i < len(scored); i++ {
		for j := i; j > 0; j-- {
			if candidateLess(scored[j], scored[j-1]) {
				scored[j], scored[j-1] = scored[j-1], scored[j]
			} else {
				break
			}
		}
	}
	return scored
}

func candidateLess(a, b candidateScore) bool {
	if a.strongContext != b.strongContext {
		return a.strongContext
	}
	if a.contextRunes != b.contextRunes {
		return a.contextRunes > b.contextRunes
	}
	if a.distance != b.distance {
		return a.distance < b.distance
	}
	return a.Start < b.Start
}

// commonSuffixRunes counts the number of trailing runes shared by a and b.
func commonSuffixRunes(a, b string) int {
	ra := []rune(a)
	rb := []rune(b)
	count := 0
	for count < len(ra) && count < len(rb) && ra[len(ra)-1-count] == rb[len(rb)-1-count] {
		count++
	}
	return count
}

// commonPrefixRunes counts the number of leading runes shared by a and b.
func commonPrefixRunes(a, b string) int {
	ra := []rune(a)
	rb := []rune(b)
	count := 0
	for count < len(ra) && count < len(rb) && ra[count] == rb[count] {
		count++
	}
	return count
}

// pickCreationOccurrence chooses the occurrence to anchor when the quote is
// repeated. Client hints win when they point at the quote; otherwise the
// occurrence nearest the hinted offset is used, falling back to the first.
func pickCreationOccurrence(doc string, occurrences []Range, quote string, hintStart, hintEnd int) Range {
	if hintStart >= 0 && hintEnd > hintStart && hintEnd <= len(doc) && doc[hintStart:hintEnd] == quote {
		for _, occ := range occurrences {
			if occ.Start == hintStart && occ.End == hintEnd {
				return occ
			}
		}
	}

	if hintStart > 0 {
		best := occurrences[0]
		bestDistance := absInt(occurrences[0].Start - hintStart)
		for _, occ := range occurrences[1:] {
			distance := absInt(occ.Start - hintStart)
			if distance < bestDistance {
				best = occ
				bestDistance = distance
			}
		}
		return best
	}

	return occurrences[0]
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// UTF8RuneCount returns the number of runes in s (used by tests and callers
// that need rune-sized context windows).
func UTF8RuneCount(s string) int {
	return utf8.RuneCountInString(s)
}
