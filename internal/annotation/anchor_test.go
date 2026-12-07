// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package annotation

import (
	"errors"
	"strings"
	"testing"
)

// Two fixed article body versions. V2 is the body after a re-fetch: a new
// leading paragraph is inserted and an unrelated sentence is reworded, while
// the two highlighted sentences stay verbatim. The phrase "银杏书签" occurs
// twice in both versions (once in each of two different sentences), which is
// the repeated-phrase disambiguation case.
const (
	bodyV1 = "" +
		"晨光落在书桌上，我翻开那本旧书。\n" +
		"书页间夹着一枚银杏书签，叶脉依然清晰。\n" +
		"风从窗缝里进来，带着远处桂花的香气。\n" +
		"集市的旧书摊上也摆着一枚银杏书签，只是颜色更深。\n" +
		"傍晚时分，我把两行批注写在书页的空白处。"

	bodyV2 = "" +
		"【重新抓取的新版正文】开头新增了一段说明文字，记录这次修订。\n" +
		"晨光落在书桌上，我翻开那本旧书。\n" +
		"书页间夹着一枚银杏书签，叶脉依然清晰。\n" +
		"风从窗缝里吹进来，带着远处桂花的香气。\n" +
		"集市的旧书摊上也摆着一枚银杏书签，只是颜色更深。\n" +
		"傍晚时分，我把两行批注写在书页的空白处。"

	// bodyV3 rewrites the first highlighted sentence, so its quote disappears.
	bodyV3 = "" +
		"【重新抓取的新版正文】开头新增了一段说明文字，记录这次修订。\n" +
		"晨光落在书桌上，我翻开那本旧书。\n" +
		"书页间夹着一枚自制的枫叶书签，叶脉已经看不清了。\n" +
		"风从窗缝里吹进来，带着远处桂花的香气。\n" +
		"集市的旧书摊上也摆着一枚银杏书签，只是颜色更深。\n" +
		"傍晚时分，我把两行批注写在书页的空白处。"

	// sentenceA is the first of the two sentences the user highlights.
	sentenceA = "书页间夹着一枚银杏书签，叶脉依然清晰。"
	// sentenceB is the second highlighted sentence.
	sentenceB = "傍晚时分，我把两行批注写在书页的空白处。"
	// repeatedPhrase appears twice in every body version.
	repeatedPhrase = "银杏书签"
)

func TestNormalizeAndChecksum(t *testing.T) {
	if got := Normalize("  hello\n\tworld  \n"); got != "hello world" {
		t.Fatalf("Normalize = %q, want %q", got, "hello world")
	}
	if got := Normalize("中文\t\t句子\n之间"); got != "中文 句子 之间" {
		t.Fatalf("Normalize CJK = %q", got)
	}

	sum := Checksum("hello world")
	if len(sum) != 64 || sum != Checksum("hello\t\nworld") {
		t.Fatalf("checksum should be a stable sha256 hex of normalized text, got %q", sum)
	}
	if ContentVersion(bodyV1) == ContentVersion(bodyV2) {
		t.Fatal("the two fixed body versions must have different content versions")
	}
}

func TestBuildAnchorCapturesRangeChecksumAndContext(t *testing.T) {
	anchor, err := BuildAnchor(bodyV1, sentenceA, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	doc := Normalize(bodyV1)
	if anchor.Quote != sentenceA {
		t.Fatalf("Quote = %q", anchor.Quote)
	}
	if got := doc[anchor.Start:anchor.End]; got != Normalize(sentenceA) {
		t.Fatalf("stored range does not cover the quote: got %q", got)
	}
	if anchor.QuoteChecksum != Checksum(sentenceA) {
		t.Fatal("quote checksum mismatch")
	}
	if anchor.ContentVersion != ContentVersion(bodyV1) {
		t.Fatal("content version should digest the captured body")
	}
	if !strings.Contains(anchor.Prefix, "晨光落在书桌上") {
		t.Fatalf("prefix context should capture the preceding sentence, got %q", anchor.Prefix)
	}
	if !strings.Contains(anchor.Suffix, "风从窗缝里进来") {
		t.Fatalf("suffix context should capture the following sentence, got %q", anchor.Suffix)
	}

	if _, err := BuildAnchor(bodyV1, "这句话在正文里根本不存在。", 0, 0); !errors.Is(err, ErrQuoteNotFound) {
		t.Fatalf("expected ErrQuoteNotFound, got %v", err)
	}
	if _, err := BuildAnchor(bodyV1, "   \n\t", 0, 0); !errors.Is(err, ErrEmptyQuote) {
		t.Fatalf("expected ErrEmptyQuote, got %v", err)
	}
}

func TestLocateSameVersionUsesStoredRange(t *testing.T) {
	anchor, err := BuildAnchor(bodyV1, sentenceA, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	loc := Locate(bodyV1, *anchor)
	if loc.Status != StatusActive || loc.Reason != ReasonExact {
		t.Fatalf("same-version anchor should resolve exactly, got status=%s reason=%s", loc.Status, loc.Reason)
	}
	if loc.Start != anchor.Start || loc.End != anchor.End {
		t.Fatalf("exact relocation changed offsets: %+v vs anchor %+v", loc, anchor)
	}
}

// TestLocateTwoBodyVersions verifies that both highlighted sentences are
// accurately re-located in the re-fetched V2 body and remain visible (active)
// with ranges that verify against the stored checksum.
func TestLocateTwoBodyVersions(t *testing.T) {
	anchorA, err := BuildAnchor(bodyV1, sentenceA, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	anchorB, err := BuildAnchor(bodyV1, sentenceB, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	docV2 := Normalize(bodyV2)

	for name, anchor := range map[string]*Anchor{"sentenceA": anchorA, "sentenceB": anchorB} {
		loc := Locate(bodyV2, *anchor)
		if loc.Status != StatusActive {
			t.Fatalf("%s: expected active relocation in V2, got pending (%s)", name, loc.Reason)
		}
		if loc.Reason != ReasonRelocated {
			t.Fatalf("%s: expected relocated reason, got %s", name, loc.Reason)
		}
		if loc.Start >= loc.End || loc.End > len(docV2) {
			t.Fatalf("%s: invalid range %+v (doc len %d)", name, loc, len(docV2))
		}
		got := docV2[loc.Start:loc.End]
		if got != Normalize(strings.TrimSpace(anchor.Quote)) {
			t.Fatalf("%s: relocated range = %q, want %q", name, got, anchor.Quote)
		}
		if Checksum(got) != anchor.QuoteChecksum {
			t.Fatalf("%s: relocated range fails the checksum summary", name)
		}
	}

	// The inserted V2 prefix shifts every offset forward.
	locA := Locate(bodyV2, *anchorA)
	if locA.Start <= anchorA.Start {
		t.Fatalf("expected shifted offset after prefix insertion: new=%d old=%d", locA.Start, anchorA.Start)
	}

	// The two highlights must land on distinct ranges.
	locB := Locate(bodyV2, *anchorB)
	if locA.Start == locB.Start {
		t.Fatal("the two sentence highlights collapsed onto the same range")
	}
}

// TestLocateRepeatedPhrase verifies the one repeated phrase: anchors for the
// first and second occurrence must each relocate to their own instance in V2
// thanks to the stored context, and an context-less anchor over the repeated
// phrase must be marked pending as ambiguous.
func TestLocateRepeatedPhrase(t *testing.T) {
	docV1 := Normalize(bodyV1)
	docV2 := Normalize(bodyV2)
	occurrencesV2 := FindOccurrences(docV2, repeatedPhrase)
	if len(occurrencesV2) != 2 {
		t.Fatalf("fixture must contain exactly two occurrences of %q in V2, got %d", repeatedPhrase, len(occurrencesV2))
	}

	// Anchor C: the repeated phrase as selected at its first V1 occurrence,
	// with the context captured by BuildAnchor.
	firstV1 := FindOccurrences(docV1, repeatedPhrase)[0]
	anchorC := &Anchor{
		Quote:          repeatedPhrase,
		Start:          firstV1.Start,
		End:            firstV1.End,
		QuoteChecksum:  Checksum(repeatedPhrase),
		ContentVersion: ContentVersion(bodyV1),
		Prefix:         ContextBefore(docV1, firstV1.Start, ContextWindowRunes),
		Suffix:         ContextAfter(docV1, firstV1.End, ContextWindowRunes),
	}

	locC := Locate(bodyV2, *anchorC)
	if locC.Status != StatusActive || locC.Reason != ReasonRelocated {
		t.Fatalf("first occurrence should be relocated via context, got %+v", locC)
	}
	if locC.Start != occurrencesV2[0].Start || locC.End != occurrencesV2[0].End {
		t.Fatalf("anchor C landed at %+v, want first V2 occurrence %+v", locC, occurrencesV2[0])
	}
	if !strings.HasPrefix(docV2[locC.End:], "，叶脉依然清晰") {
		t.Fatalf("anchor C should sit next to the 叶脉 context, got following text %q", docV2[locC.End:locC.End+20])
	}

	// Anchor D: the same phrase selected at the second V1 occurrence.
	secondV1 := FindOccurrences(docV1, repeatedPhrase)[1]
	anchorD := &Anchor{
		Quote:          repeatedPhrase,
		Start:          secondV1.Start,
		End:            secondV1.End,
		QuoteChecksum:  Checksum(repeatedPhrase),
		ContentVersion: ContentVersion(bodyV1),
		Prefix:         ContextBefore(docV1, secondV1.Start, ContextWindowRunes),
		Suffix:         ContextAfter(docV1, secondV1.End, ContextWindowRunes),
	}

	locD := Locate(bodyV2, *anchorD)
	if locD.Status != StatusActive || locD.Reason != ReasonRelocated {
		t.Fatalf("second occurrence should be relocated via context, got %+v", locD)
	}
	if locD.Start != occurrencesV2[1].Start || locD.End != occurrencesV2[1].End {
		t.Fatalf("anchor D landed at %+v, want second V2 occurrence %+v", locD, occurrencesV2[1])
	}
	if locC.Start == locD.Start {
		t.Fatal("the two repeated-phrase anchors must remain distinct")
	}
	if !strings.HasPrefix(docV2[locD.End:], "，只是颜色更深") {
		t.Fatalf("anchor D should sit next to the 旧书摊 context, got %q", docV2[locD.End:locD.End+20])
	}

	// A bare repeated-phrase anchor without disambiguating context cannot be
	// relocated accurately: it must be flagged pending (待确认), not guessed.
	ambiguous := &Anchor{
		Quote:         repeatedPhrase,
		Start:         firstV1.Start,
		End:           firstV1.End,
		QuoteChecksum: Checksum(repeatedPhrase),
	}
	locAmbiguous := Locate(bodyV2, *ambiguous)
	if locAmbiguous.Status != StatusPending || locAmbiguous.Reason != ReasonAmbiguous {
		t.Fatalf("context-less repeated quote must be pending/ambiguous, got %+v", locAmbiguous)
	}

	// A checksum that does not verify against any candidate is also pending.
	tampered := *anchorC
	tampered.QuoteChecksum = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	locTampered := Locate(bodyV2, tampered)
	if locTampered.Status != StatusPending || locTampered.Reason != ReasonChecksum {
		t.Fatalf("bad checksum must yield pending/checksum_mismatch, got %+v", locTampered)
	}
}

// TestLocateChangedBodyMarksPending covers the body version where the quoted
// sentence was rewritten: the annotation must stop displaying as anchored and
// be marked for confirmation. When the quote comes back (V2 again) it becomes
// active once more.
func TestLocateChangedBodyMarksPending(t *testing.T) {
	anchorA, err := BuildAnchor(bodyV1, sentenceA, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	loc := Locate(bodyV3, *anchorA)
	if loc.Status != StatusPending || loc.Reason != ReasonNotFound {
		t.Fatalf("rewritten quote must be pending/not_found, got %+v", loc)
	}

	// Re-fetching the stable V2 body again restores accurate relocation.
	locAgain := Locate(bodyV2, *anchorA)
	if locAgain.Status != StatusActive {
		t.Fatalf("quote restored in a later version should become active again, got %+v", locAgain)
	}

	// Empty quote is invalid rather than panic.
	locEmpty := Locate(bodyV2, Anchor{Quote: "   "})
	if locEmpty.Status != StatusPending || locEmpty.Reason != ReasonInvalid {
		t.Fatalf("empty quote should be pending/invalid, got %+v", locEmpty)
	}
}

func TestPlainTextFromHTML(t *testing.T) {
	htmlContent := `<article>
		<h1>标题</h1>
		<p>书页间夹着一枚银杏书签，<strong>叶脉依然清晰</strong>。</p>
		<p>傍晚时分，我把两行批注写在书页的空白处。</p>
		<script>alert("should be dropped")</script>
	</article>`

	text := PlainTextFromHTML(htmlContent)
	if !strings.Contains(text, sentenceA) {
		t.Fatalf("extracted text should contain the full highlighted sentence, got %q", text)
	}
	if !strings.Contains(text, sentenceB) {
		t.Fatalf("extracted text should contain the second sentence, got %q", text)
	}
	if strings.Contains(text, "alert") || strings.Contains(text, "script") {
		t.Fatalf("script content must be discarded, got %q", text)
	}

	// Callers feed the canonical plain text (not raw HTML) to the engine.
	anchor, err := BuildAnchor(text, sentenceA, 0, 0)
	if err != nil {
		t.Fatalf("anchor should build against extracted text: %v", err)
	}
	loc := Locate(text, *anchor)
	if loc.Status != StatusActive {
		t.Fatalf("anchor against its own extracted body should be active, got %+v", loc)
	}

	if got := PlainTextFromHTML(""); got != "" {
		t.Fatalf("empty HTML should yield empty text, got %q", got)
	}
}

func TestPickCreationOccurrenceUsesHint(t *testing.T) {
	doc := Normalize(bodyV1)
	occurrences := FindOccurrences(doc, repeatedPhrase)
	if len(occurrences) != 2 {
		t.Fatalf("want 2 occurrences, got %d", len(occurrences))
	}

	// A hint pointing at the second occurrence must select it even though the
	// default is the first.
	anchor, err := BuildAnchor(bodyV1, repeatedPhrase, occurrences[1].Start, occurrences[1].End)
	if err != nil {
		t.Fatal(err)
	}
	if anchor.Start != occurrences[1].Start || anchor.End != occurrences[1].End {
		t.Fatalf("hint should pin the second occurrence, got [%d,%d) want [%d,%d)",
			anchor.Start, anchor.End, occurrences[1].Start, occurrences[1].End)
	}
}
