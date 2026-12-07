// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"database/sql"
	"os"
	"strconv"
	"testing"
	"time"

	"miniflux.app/v2/internal/annotation"
	"miniflux.app/v2/internal/database"
	"miniflux.app/v2/internal/model"
)

// Fixed article bodies used by the annotation storage tests. They mirror the
// anchor engine fixtures: V2 is a re-fetched version with an inserted prefix
// and an unrelated rewording; the two highlighted sentences stay verbatim and
// the phrase "银杏书签" occurs twice in every version.
const (
	annoBodyV1 = "" +
		"晨光落在书桌上，我翻开那本旧书。\n" +
		"书页间夹着一枚银杏书签，叶脉依然清晰。\n" +
		"风从窗缝里进来，带着远处桂花的香气。\n" +
		"集市的旧书摊上也摆着一枚银杏书签，只是颜色更深。\n" +
		"傍晚时分，我把两行批注写在书页的空白处。"

	annoBodyV2 = "" +
		"【重新抓取的新版正文】开头新增了一段说明文字，记录这次修订。\n" +
		"晨光落在书桌上，我翻开那本旧书。\n" +
		"书页间夹着一枚银杏书签，叶脉依然清晰。\n" +
		"风从窗缝里吹进来，带着远处桂花的香气。\n" +
		"集市的旧书摊上也摆着一枚银杏书签，只是颜色更深。\n" +
		"傍晚时分，我把两行批注写在书页的空白处。"

	annoBodyV3 = "" +
		"【重新抓取的新版正文】开头新增了一段说明文字，记录这次修订。\n" +
		"晨光落在书桌上，我翻开那本旧书。\n" +
		"书页间夹着一枚自制的枫叶书签，叶脉已经看不清了。\n" +
		"风从窗缝里吹进来，带着远处桂花的香气。\n" +
		"集市的旧书摊上也摆着一枚银杏书签，只是颜色更深。\n" +
		"傍晚时分，我把两行批注写在书页的空白处。"

	annoSentenceA      = "书页间夹着一枚银杏书签，叶脉依然清晰。"
	annoSentenceB      = "傍晚时分，我把两行批注写在书页的空白处。"
	annoRepeatedPhrase = "银杏书签"
)

// newAnnotationTempStorage migrates the real schema (so the new table and its
// migration are exercised) and then shadows the tables with temp copies on a
// single connection, following the established storage test pattern.
func newAnnotationTempStorage(t *testing.T) (*Storage, *sql.DB) {
	t.Helper()

	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("Set TEST_DATABASE_URL to a PostgreSQL database to run storage integration tests")
	}

	db, err := sql.Open("postgres", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	if err := database.Migrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	db.SetMaxOpenConns(1)
	// DDL and static seed data run as one multi-statement exec without parameters.
	_, err = db.Exec(`
		SET TIME ZONE 'UTC';
		CREATE TEMP TABLE users (LIKE users INCLUDING DEFAULTS);
		CREATE TEMP TABLE categories (LIKE categories INCLUDING DEFAULTS);
		CREATE TEMP TABLE feeds (LIKE feeds INCLUDING DEFAULTS);
		CREATE TEMP TABLE entries (LIKE entries INCLUDING DEFAULTS);
		CREATE TEMP TABLE entry_annotations (LIKE entry_annotations INCLUDING DEFAULTS);

		INSERT INTO users (id, username) VALUES (1, 'anno-user'), (2, 'anno-other');
		INSERT INTO categories (id, user_id, title, hide_globally) VALUES
			(10, 1, 'Anno category', false);
		INSERT INTO feeds (id, user_id, category_id, title, feed_url, site_url, hide_globally) VALUES
			(11, 1, 10, 'Anno feed', 'https://example.org/anno', 'https://example.org', false);
	`)
	if err != nil {
		t.Fatalf("create temp fixtures: %v", err)
	}

	// The two fixed body versions are passed as parameters to a single statement.
	_, err = db.Exec(`
		INSERT INTO entries (id, user_id, feed_id, hash, title, url, author, content, status, starred,
			published_at, created_at, changed_at, document_vectors, tags) VALUES
			(100, 1, 11, 'anno-100', 'Anno entry', 'https://example.org/anno/100', '', $1, 'unread', false,
				'2025-01-01', '2025-01-01', '2025-01-01', to_tsvector('x'), ARRAY[]::text[]),
			(101, 2, 11, 'anno-101', 'Other user entry', 'https://example.org/anno/101', '', $2, 'unread', false,
				'2025-01-01', '2025-01-01', '2025-01-01', to_tsvector('x'), ARRAY[]::text[]);
	`, annoBodyV1, annoBodyV1)
	if err != nil {
		t.Fatalf("seed entries: %v", err)
	}

	return NewStorage(db), db
}

func annoNormalized(doc string) string { return annotation.Normalize(doc) }

func TestAnnotationCreateListAndUserScoping(t *testing.T) {
	store, _ := newAnnotationTempStorage(t)
	docV1 := annoNormalized(annoBodyV1)
	phraseOccurrences := annotation.FindOccurrences(docV1, annoRepeatedPhrase)
	if len(phraseOccurrences) != 2 {
		t.Fatalf("fixture should have two repeated-phrase occurrences, got %d", len(phraseOccurrences))
	}

	// The user highlights the two sentences, each with a private note.
	annoA, err := store.CreateAnnotation(1, 100, &model.AnnotationCreationRequest{
		Quote: annoSentenceA,
		Note:  "在手机上继续核对这句",
	})
	if err != nil {
		t.Fatalf("create sentence A: %v", err)
	}
	if annoA.ID == 0 || annoA.Version != 1 || annoA.Status != model.AnnotationStatusActive {
		t.Fatalf("unexpected created annotation: %+v", annoA)
	}
	if got := docV1[annoA.StartOffset:annoA.EndOffset]; got != annoNormalized(annoSentenceA) {
		t.Fatalf("stored range does not cover quote A: %q", got)
	}
	if annoA.QuoteChecksum != annotation.Checksum(annoSentenceA) || annoA.ContentVersion != annotation.ContentVersion(annoBodyV1) {
		t.Fatal("checksum/content version not stored correctly")
	}
	if annoA.Note != "在手机上继续核对这句" {
		t.Fatalf("note not persisted: %q", annoA.Note)
	}

	annoB, err := store.CreateAnnotation(1, 100, &model.AnnotationCreationRequest{
		Quote: annoSentenceB,
		Note:  "第二句的备注",
	})
	if err != nil {
		t.Fatalf("create sentence B: %v", err)
	}

	// The repeated phrase selected at its first occurrence (no hint).
	annoC, err := store.CreateAnnotation(1, 100, &model.AnnotationCreationRequest{
		Quote: annoRepeatedPhrase,
		Note:  "第一次出现的银杏书签",
	})
	if err != nil {
		t.Fatalf("create repeated phrase C: %v", err)
	}
	if annoC.StartOffset != int64(phraseOccurrences[0].Start) || annoC.EndOffset != int64(phraseOccurrences[0].End) {
		t.Fatalf("C should anchor the first occurrence, got [%d,%d) want [%d,%d)",
			annoC.StartOffset, annoC.EndOffset, phraseOccurrences[0].Start, phraseOccurrences[0].End)
	}

	// The same phrase at the second occurrence, pinned by a client hint.
	annoD, err := store.CreateAnnotation(1, 100, &model.AnnotationCreationRequest{
		Quote: annoRepeatedPhrase,
		Note:  "第二次出现的银杏书签",
		Start: int64(phraseOccurrences[1].Start),
		End:   int64(phraseOccurrences[1].End),
	})
	if err != nil {
		t.Fatalf("create repeated phrase D: %v", err)
	}
	if annoD.StartOffset != int64(phraseOccurrences[1].Start) {
		t.Fatalf("D should anchor the second occurrence, got start %d want %d", annoD.StartOffset, phraseOccurrences[1].Start)
	}

	listed, err := store.ListAnnotationsByEntry(1, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 4 {
		t.Fatalf("want 4 annotations, got %d", len(listed))
	}
	// Document order: sentence A starts first, then the phrase inside it,
	// then the second phrase, then sentence B.
	if listed[0].ID != annoA.ID || listed[1].ID != annoC.ID || listed[2].ID != annoD.ID || listed[3].ID != annoB.ID {
		t.Fatalf("annotations not ordered by text range: %d %d %d %d",
			listed[0].ID, listed[1].ID, listed[2].ID, listed[3].ID)
	}

	// User scoping: user 2 must not see or touch user 1's annotations.
	otherList, err := store.ListAnnotationsByEntry(2, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(otherList) != 0 {
		t.Fatalf("user 2 should see no annotations on user 1's entry, got %d", len(otherList))
	}
	if _, err := store.GetAnnotation(2, annoA.ID); err != ErrAnnotationNotFound {
		t.Fatalf("GetAnnotation across users should be ErrAnnotationNotFound, got %v", err)
	}
	if _, err := store.UpdateAnnotationNote(2, annoA.ID, 1, "intrusion"); err != ErrAnnotationNotFound {
		t.Fatalf("cross-user update should be ErrAnnotationNotFound, got %v", err)
	}
	if err := store.DeleteAnnotation(2, annoA.ID); err != ErrAnnotationNotFound {
		t.Fatalf("cross-user delete should be ErrAnnotationNotFound, got %v", err)
	}

	// A quote absent from the body is rejected at creation.
	if _, err := store.CreateAnnotation(1, 100, &model.AnnotationCreationRequest{
		Quote: "正文里完全没有的一句话",
	}); err != ErrAnnotationQuoteNotInBody {
		t.Fatalf("missing quote should map to ErrAnnotationQuoteNotInBody, got %v", err)
	}

	// An entry owned by another user is not addressable.
	if _, err := store.CreateAnnotation(2, 100, &model.AnnotationCreationRequest{Quote: annoSentenceA}); err != ErrEntryNotFound {
		t.Fatalf("creating on another user's entry should be ErrEntryNotFound, got %v", err)
	}
}

func TestAnnotationOptimisticVersionConditionalUpdate(t *testing.T) {
	store, _ := newAnnotationTempStorage(t)

	annoA, err := store.CreateAnnotation(1, 100, &model.AnnotationCreationRequest{
		Quote: annoSentenceA,
		Note:  "original note",
	})
	if err != nil {
		t.Fatal(err)
	}

	// First concurrent edit using the observed version 1 succeeds and bumps.
	updated, err := store.UpdateAnnotationNote(1, annoA.ID, 1, "edited from phone")
	if err != nil {
		t.Fatalf("conditional update with current version: %v", err)
	}
	if updated.Version != 2 || updated.Note != "edited from phone" {
		t.Fatalf("update did not bump version/keep note: %+v", updated)
	}

	// A stale client still holding version 1 must lose the race.
	if _, err := store.UpdateAnnotationNote(1, annoA.ID, 1, "stale overwrite"); err != ErrAnnotationVersionConflict {
		t.Fatalf("stale version should conflict, got %v", err)
	}

	// The stale write must not have changed the note.
	fresh, err := store.GetAnnotation(1, annoA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Note != "edited from phone" || fresh.Version != 2 {
		t.Fatalf("conflicting write was applied: note=%q version=%d", fresh.Note, fresh.Version)
	}

	// Retrying with the new version succeeds.
	updated2, err := store.UpdateAnnotationNote(1, annoA.ID, 2, "merged note")
	if err != nil {
		t.Fatalf("retry with current version: %v", err)
	}
	if updated2.Version != 3 {
		t.Fatalf("expected version 3, got %d", updated2.Version)
	}

	// Unknown annotation yields not-found even with a plausible version.
	if _, err := store.UpdateAnnotationNote(1, 999999, 1, "x"); err != ErrAnnotationNotFound {
		t.Fatalf("unknown annotation should be ErrAnnotationNotFound, got %v", err)
	}

	// Delete is owner-scoped and idempotent-ish.
	if err := store.DeleteAnnotation(1, annoA.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := store.DeleteAnnotation(1, annoA.ID); err != ErrAnnotationNotFound {
		t.Fatalf("second delete should be ErrAnnotationNotFound, got %v", err)
	}
}

// TestAnnotationReconcileTwoBodyVersionsAndRepeatedPhrase is the end-to-end
// anchor/visibility check against the two fixed body versions: after the body
// is replaced by V2, every anchor must be accurately re-located and active; a
// context-less repeated-phrase anchor becomes pending (待确认); after V3
// rewrites a sentence its anchor becomes pending and recovers on V2.
func TestAnnotationReconcileTwoBodyVersionsAndRepeatedPhrase(t *testing.T) {
	store, db := newAnnotationTempStorage(t)

	annoA, err := store.CreateAnnotation(1, 100, &model.AnnotationCreationRequest{Quote: annoSentenceA, Note: "A"})
	if err != nil {
		t.Fatal(err)
	}
	annoB, err := store.CreateAnnotation(1, 100, &model.AnnotationCreationRequest{Quote: annoSentenceB, Note: "B"})
	if err != nil {
		t.Fatal(err)
	}
	annoC, err := store.CreateAnnotation(1, 100, &model.AnnotationCreationRequest{Quote: annoRepeatedPhrase, Note: "C-first"})
	if err != nil {
		t.Fatal(err)
	}
	docV1 := annoNormalized(annoBodyV1)
	second := annotation.FindOccurrences(docV1, annoRepeatedPhrase)[1]
	annoD, err := store.CreateAnnotation(1, 100, &model.AnnotationCreationRequest{
		Quote: annoRepeatedPhrase, Note: "D-second",
		Start: int64(second.Start), End: int64(second.End),
	})
	if err != nil {
		t.Fatal(err)
	}

	replaceBody := func(body string) {
		t.Helper()
		if _, err := db.Exec(`UPDATE entries SET content=$1 WHERE id=100`, body); err != nil {
			t.Fatalf("replace body: %v", err)
		}
	}

	// Re-fetch → fixed version V2.
	replaceBody(annoBodyV2)
	reconciled, err := store.ReconcileEntryAnnotations(1, 100)
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[int64]*model.Annotation, len(reconciled))
	for _, a := range reconciled {
		byID[a.ID] = a
	}

	docV2 := annoNormalized(annoBodyV2)
	expectRange := func(quote string, occurrence int) (int64, int64) {
		occs := annotation.FindOccurrences(docV2, annoNormalized(quote))
		if len(occs) <= occurrence {
			t.Fatalf("quote %q has no occurrence %d in V2 (found %d)", quote, occurrence, len(occs))
		}
		return int64(occs[occurrence].Start), int64(occs[occurrence].End)
	}

	checkActive := func(a *model.Annotation, wantStart, wantEnd int64) {
		t.Helper()
		if a.Status != model.AnnotationStatusActive {
			t.Fatalf("annotation %d (%q) should be active after accurate relocation, got %s", a.ID, a.Quote, a.Status)
		}
		if a.StartOffset != wantStart || a.EndOffset != wantEnd {
			t.Fatalf("annotation %d range = [%d,%d), want [%d,%d)", a.ID, a.StartOffset, a.EndOffset, wantStart, wantEnd)
		}
		if got := docV2[a.StartOffset:a.EndOffset]; annotation.Checksum(got) != a.QuoteChecksum {
			t.Fatalf("annotation %d relocated range fails checksum", a.ID)
		}
		if a.ContentVersion != annotation.ContentVersion(annoBodyV2) {
			t.Fatalf("annotation %d content version was not refreshed to V2", a.ID)
		}
	}

	s, e := expectRange(annoSentenceA, 0)
	checkActive(byID[annoA.ID], s, e)
	s, e = expectRange(annoSentenceB, 0)
	checkActive(byID[annoB.ID], s, e)
	s, e = expectRange(annoRepeatedPhrase, 0)
	checkActive(byID[annoC.ID], s, e)
	s, e = expectRange(annoRepeatedPhrase, 1)
	checkActive(byID[annoD.ID], s, e)

	// A context-less anchor over the repeated phrase (e.g. written by another
	// client without context) cannot be uniquely placed in V2 → pending.
	_, err = db.Exec(`
		INSERT INTO entry_annotations
			(user_id, entry_id, quote, note, content_version, quote_checksum,
			 start_offset, end_offset, prefix_context, suffix_context, status, version)
		VALUES (1, 100, $1, 'E-no-context', $2, $3, 0, 4, '', '', 'active', 1)
	`, annoRepeatedPhrase, annotation.ContentVersion(annoBodyV1), annotation.Checksum(annoRepeatedPhrase))
	if err != nil {
		t.Fatalf("insert context-less anchor: %v", err)
	}
	reconciled, err = store.ReconcileEntryAnnotations(1, 100)
	if err != nil {
		t.Fatal(err)
	}
	var annoE *model.Annotation
	for _, a := range reconciled {
		if a.Note == "E-no-context" {
			annoE = a
		}
	}
	if annoE == nil {
		t.Fatal("context-less annotation missing from list")
	}
	if annoE.Status != model.AnnotationStatusPending {
		t.Fatalf("context-less repeated phrase must be pending in V2, got %s", annoE.Status)
	}

	// Re-fetch → V3 rewrites sentence A; phrase now occurs only once.
	replaceBody(annoBodyV3)
	reconciled, err = store.ReconcileEntryAnnotations(1, 100)
	if err != nil {
		t.Fatal(err)
	}
	byID = make(map[int64]*model.Annotation, len(reconciled))
	for _, a := range reconciled {
		byID[a.ID] = a
	}
	if byID[annoA.ID].Status != model.AnnotationStatusPending {
		t.Fatalf("rewritten sentence A must be pending in V3, got %s", byID[annoA.ID].Status)
	}
	// The ambiguous E becomes resolvable when the phrase has a single occurrence.
	if byID[annoE.ID].Status != model.AnnotationStatusActive {
		t.Fatalf("context-less E should relocate uniquely in V3, got %s", byID[annoE.ID].Status)
	}
	// B is untouched and stays active.
	if byID[annoB.ID].Status != model.AnnotationStatusActive {
		t.Fatalf("sentence B should remain active in V3, got %s", byID[annoB.ID].Status)
	}

	// Re-fetch back to V2: A recovers and E is ambiguous again.
	replaceBody(annoBodyV2)
	reconciled, err = store.ReconcileEntryAnnotations(1, 100)
	if err != nil {
		t.Fatal(err)
	}
	byID = make(map[int64]*model.Annotation, len(reconciled))
	for _, a := range reconciled {
		byID[a.ID] = a
	}
	if byID[annoA.ID].Status != model.AnnotationStatusActive {
		t.Fatalf("sentence A should become active again on V2, got %s", byID[annoA.ID].Status)
	}
	if byID[annoE.ID].Status != model.AnnotationStatusPending {
		t.Fatalf("E should be pending again with two V2 occurrences, got %s", byID[annoE.ID].Status)
	}
}

// TestAnnotationCascadeDeleteWithEntry verifies the real foreign key removes
// annotations when an article row is deleted (the path used by feed removal,
// history flush and archiving), and that the explicit cleanup helper works too.
func TestAnnotationCascadeDeleteWithEntry(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("Set TEST_DATABASE_URL to a PostgreSQL database to run storage integration tests")
	}

	db, err := sql.Open("postgres", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := database.Migrate(db); err != nil {
		t.Fatal(err)
	}

	// Create a real user/category/feed/entry chain and two annotations.
	var userID, categoryID, feedID, entryID int64
	if err := db.QueryRow(`INSERT INTO users (username, password, is_admin) VALUES ($1, 'x', false) RETURNING id`,
		"anno-cascade-user-"+annoUniqueSuffix()).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM users WHERE id=$1`, userID)
	})
	if err := db.QueryRow(`INSERT INTO categories (user_id, title) VALUES ($1, 'cascade cat') RETURNING id`, userID).Scan(&categoryID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`INSERT INTO feeds (user_id, category_id, title, feed_url, site_url)
		VALUES ($1, $2, 'cascade feed', $3, 'https://example.org') RETURNING id`,
		userID, categoryID, "https://example.org/cascade-"+annoUniqueSuffix()).Scan(&feedID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`INSERT INTO entries (user_id, feed_id, hash, published_at, created_at, changed_at, title, url, content)
		VALUES ($1, $2, $3, now(), now(), now(), 'cascade entry', 'https://example.org/cascade', $4) RETURNING id`,
		userID, feedID, "cascade-hash-"+annoUniqueSuffix(), annoBodyV1).Scan(&entryID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO entry_annotations
		(user_id, entry_id, quote, note, content_version, quote_checksum, start_offset, end_offset)
		VALUES ($1, $2, $3, 'private note', $4, $5, 0, 4)`,
		userID, entryID, annoRepeatedPhrase, annotation.ContentVersion(annoBodyV1), annotation.Checksum(annoRepeatedPhrase)); err != nil {
		t.Fatal(err)
	}

	var countBefore int
	if err := db.QueryRow(`SELECT count(*) FROM entry_annotations WHERE entry_id=$1`, entryID).Scan(&countBefore); err != nil {
		t.Fatal(err)
	}
	if countBefore != 1 {
		t.Fatalf("want 1 annotation before entry deletion, got %d", countBefore)
	}

	// Deleting the article (as FlushHistory/ArchiveEntries/feed cascade do).
	if _, err := db.Exec(`DELETE FROM entries WHERE id=$1`, entryID); err != nil {
		t.Fatalf("delete entry: %v", err)
	}
	var countAfter int
	if err := db.QueryRow(`SELECT count(*) FROM entry_annotations WHERE entry_id=$1`, entryID).Scan(&countAfter); err != nil {
		t.Fatal(err)
	}
	if countAfter != 0 {
		t.Fatalf("annotations must be cascade-deleted with the entry, %d remain", countAfter)
	}

	// The explicit helper cleans annotations for a still-existing entry.
	if err := db.QueryRow(`INSERT INTO entries (user_id, feed_id, hash, published_at, created_at, changed_at, title, url, content)
		VALUES ($1, $2, $3, now(), now(), now(), 'cascade entry 2', 'https://example.org/cascade2', $4) RETURNING id`,
		userID, feedID, "cascade-hash2-"+annoUniqueSuffix(), annoBodyV1).Scan(&entryID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO entry_annotations
		(user_id, entry_id, quote, note, content_version, quote_checksum, start_offset, end_offset)
		VALUES ($1, $2, $3, 'n2', $4, $5, 0, 4)`,
		userID, entryID, annoSentenceA, annotation.ContentVersion(annoBodyV1), annotation.Checksum(annoSentenceA)); err != nil {
		t.Fatal(err)
	}
	store := NewStorage(db)
	if err := store.DeleteAnnotationsByEntryID(entryID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM entry_annotations WHERE entry_id=$1`, entryID).Scan(&countAfter); err != nil {
		t.Fatal(err)
	}
	if countAfter != 0 {
		t.Fatalf("DeleteAnnotationsByEntryID should remove all rows, %d remain", countAfter)
	}
}

func annoUniqueSuffix() string {
	return strconv.FormatInt(time.Now().UnixNano(), 10)
}
