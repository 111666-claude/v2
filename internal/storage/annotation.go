// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage // import "miniflux.app/v2/internal/storage"

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"miniflux.app/v2/internal/annotation"
	"miniflux.app/v2/internal/model"
)

// Annotation errors.
var (
	// ErrAnnotationNotFound is returned when an annotation does not exist or
	// belongs to another user.
	ErrAnnotationNotFound = errors.New("store: annotation not found")

	// ErrAnnotationVersionConflict is returned when a conditional update uses
	// a version that is no longer current (concurrent edit).
	ErrAnnotationVersionConflict = errors.New("store: annotation version conflict")

	// ErrAnnotationQuoteNotInBody is returned when the submitted quote cannot
	// be found in the current article body at creation time.
	ErrAnnotationQuoteNotInBody = errors.New("store: annotation quote not found in article body")
)

// annotationColumns is the canonical SELECT/RETURNING column list.
const annotationColumns = `
	id, user_id, entry_id, quote, note, content_version, quote_checksum,
	start_offset, end_offset, prefix_context, suffix_context, status, version,
	created_at, updated_at
`

type annotationScanner interface {
	Scan(dest ...any) error
}

func scanAnnotation(row annotationScanner) (*model.Annotation, error) {
	a := &model.Annotation{}
	if err := row.Scan(
		&a.ID,
		&a.UserID,
		&a.EntryID,
		&a.Quote,
		&a.Note,
		&a.ContentVersion,
		&a.QuoteChecksum,
		&a.StartOffset,
		&a.EndOffset,
		&a.PrefixContext,
		&a.SuffixContext,
		&a.Status,
		&a.Version,
		&a.CreatedAt,
		&a.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return a, nil
}

// entryPlainText returns the canonical plain-text rendering of an entry body,
// scoped to the owning user. A NULL content is treated as an empty body.
func (s *Storage) entryPlainText(userID, entryID int64) (string, error) {
	var content sql.NullString
	err := s.db.QueryRow(`SELECT content FROM entries WHERE id=$1 AND user_id=$2`, entryID, userID).Scan(&content)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrEntryNotFound
	}
	if err != nil {
		return "", fmt.Errorf(`store: unable to load entry #%d: %v`, entryID, err)
	}
	return annotation.PlainTextFromHTML(content.String), nil
}

// CreateAnnotation anchors the submitted quote against the current entry body,
// persists the article version, text range and checksum summary, and stores the
// private note. The entry must belong to the given user.
func (s *Storage) CreateAnnotation(userID, entryID int64, request *model.AnnotationCreationRequest) (*model.Annotation, error) {
	plainText, err := s.entryPlainText(userID, entryID)
	if err != nil {
		return nil, err
	}

	quote := strings.TrimSpace(request.Quote)
	anchor, err := annotation.BuildAnchor(plainText, quote, int(request.Start), int(request.End))
	if errors.Is(err, annotation.ErrEmptyQuote) {
		return nil, ErrAnnotationQuoteNotInBody
	}
	if errors.Is(err, annotation.ErrQuoteNotFound) {
		return nil, ErrAnnotationQuoteNotInBody
	}
	if err != nil {
		return nil, fmt.Errorf(`store: unable to anchor quote for entry #%d: %w`, entryID, err)
	}

	annotationRecord := &model.Annotation{
		UserID:         userID,
		EntryID:        entryID,
		Quote:          quote,
		Note:           request.Note,
		ContentVersion: anchor.ContentVersion,
		QuoteChecksum:  anchor.QuoteChecksum,
		StartOffset:    int64(anchor.Start),
		EndOffset:      int64(anchor.End),
		PrefixContext:  anchor.Prefix,
		SuffixContext:  anchor.Suffix,
		Status:         model.AnnotationStatusActive,
		Version:        1,
	}

	query := `
		INSERT INTO entry_annotations (
			user_id, entry_id, quote, note, content_version, quote_checksum,
			start_offset, end_offset, prefix_context, suffix_context, status, version
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 1)
		RETURNING ` + annotationColumns

	row := s.db.QueryRow(
		query,
		annotationRecord.UserID,
		annotationRecord.EntryID,
		annotationRecord.Quote,
		annotationRecord.Note,
		annotationRecord.ContentVersion,
		annotationRecord.QuoteChecksum,
		annotationRecord.StartOffset,
		annotationRecord.EndOffset,
		annotationRecord.PrefixContext,
		annotationRecord.SuffixContext,
		annotationRecord.Status,
	)

	created, err := scanAnnotation(row)
	if err != nil {
		return nil, fmt.Errorf(`store: unable to create annotation for entry #%d: %v`, entryID, err)
	}
	return created, nil
}

// GetAnnotation returns a single annotation scoped to its owner.
func (s *Storage) GetAnnotation(userID, annotationID int64) (*model.Annotation, error) {
	query := `SELECT ` + annotationColumns + ` FROM entry_annotations WHERE id=$1 AND user_id=$2`
	annotationRecord, err := scanAnnotation(s.db.QueryRow(query, annotationID, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAnnotationNotFound
	}
	if err != nil {
		return nil, fmt.Errorf(`store: unable to get annotation #%d: %v`, annotationID, err)
	}
	return annotationRecord, nil
}

// ListAnnotationsByEntry returns all of the user's annotations for one entry,
// in document order. It does not reconcile anchors; callers that need current
// relocation status use ReconcileEntryAnnotations.
func (s *Storage) ListAnnotationsByEntry(userID, entryID int64) (model.Annotations, error) {
	query := `
		SELECT ` + annotationColumns + `
		FROM entry_annotations
		WHERE user_id=$1 AND entry_id=$2
		ORDER BY start_offset ASC, id ASC
	`

	rows, err := s.db.Query(query, userID, entryID)
	if err != nil {
		return nil, fmt.Errorf(`store: unable to list annotations for entry #%d: %v`, entryID, err)
	}
	defer rows.Close()

	annotations := make(model.Annotations, 0)
	for rows.Next() {
		annotationRecord, err := scanAnnotation(rows)
		if err != nil {
			return nil, fmt.Errorf(`store: unable to scan annotation: %v`, err)
		}
		annotations = append(annotations, annotationRecord)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(`store: unable to iterate annotations: %v`, err)
	}
	return annotations, nil
}

// UpdateAnnotationNote updates the private note only when the supplied version
// matches the stored one. A mismatch returns ErrAnnotationVersionConflict so
// the caller can refresh and merge; the version is incremented on success.
func (s *Storage) UpdateAnnotationNote(userID, annotationID, expectedVersion int64, note string) (*model.Annotation, error) {
	query := `
		UPDATE entry_annotations
		SET note=$1, version=version+1, updated_at=now()
		WHERE id=$2 AND user_id=$3 AND version=$4
		RETURNING ` + annotationColumns

	updated, err := scanAnnotation(s.db.QueryRow(query, note, annotationID, userID, expectedVersion))
	if errors.Is(err, sql.ErrNoRows) {
		// Distinguish a missing/foreign annotation from a stale version.
		if _, getErr := s.GetAnnotation(userID, annotationID); getErr != nil {
			return nil, getErr
		}
		return nil, ErrAnnotationVersionConflict
	}
	if err != nil {
		return nil, fmt.Errorf(`store: unable to update annotation #%d: %v`, annotationID, err)
	}
	return updated, nil
}

// DeleteAnnotation removes one annotation owned by the user.
func (s *Storage) DeleteAnnotation(userID, annotationID int64) error {
	result, err := s.db.Exec(`DELETE FROM entry_annotations WHERE id=$1 AND user_id=$2`, annotationID, userID)
	if err != nil {
		return fmt.Errorf(`store: unable to delete annotation #%d: %v`, annotationID, err)
	}

	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf(`store: unable to delete annotation #%d: %v`, annotationID, err)
	}
	if count == 0 {
		return ErrAnnotationNotFound
	}
	return nil
}

// DeleteAnnotationsByEntryID removes every annotation attached to an entry.
// The entry_annotations foreign key already cascades on entry deletion; this
// helper is provided for explicit cleanup paths and tests.
func (s *Storage) DeleteAnnotationsByEntryID(entryID int64) error {
	if _, err := s.db.Exec(`DELETE FROM entry_annotations WHERE entry_id=$1`, entryID); err != nil {
		return fmt.Errorf(`store: unable to delete annotations for entry #%d: %v`, entryID, err)
	}
	return nil
}

// ReconcileEntryAnnotations re-locates every annotation of an entry against the
// current body. Anchors that resolve uniquely get their range and body version
// refreshed and are marked active; anchors that disappeared or are ambiguous are
// marked pending confirmation. It returns the freshly persisted list.
//
// Reconciliation only updates anchor coordinates/status (and the body version),
// never the note or the optimistic version used by concurrent note edits.
func (s *Storage) ReconcileEntryAnnotations(userID, entryID int64) (model.Annotations, error) {
	plainText, err := s.entryPlainText(userID, entryID)
	if err != nil {
		return nil, err
	}

	annotations, err := s.ListAnnotationsByEntry(userID, entryID)
	if err != nil {
		return nil, err
	}

	currentVersion := annotation.ContentVersion(plainText)

	for _, a := range annotations {
		loc := annotation.Locate(plainText, annotation.Anchor{
			Quote:          a.Quote,
			Start:          int(a.StartOffset),
			End:            int(a.EndOffset),
			QuoteChecksum:  a.QuoteChecksum,
			ContentVersion: a.ContentVersion,
			Prefix:         a.PrefixContext,
			Suffix:         a.SuffixContext,
		})

		switch loc.Status {
		case annotation.StatusActive:
			if a.Status == model.AnnotationStatusActive &&
				a.StartOffset == int64(loc.Start) &&
				a.EndOffset == int64(loc.End) &&
				a.ContentVersion == currentVersion {
				continue
			}

			if _, err := s.db.Exec(`
				UPDATE entry_annotations
				SET start_offset=$1, end_offset=$2, status=$3, content_version=$4, updated_at=now()
				WHERE id=$5 AND user_id=$6
			`, int64(loc.Start), int64(loc.End), model.AnnotationStatusActive, currentVersion, a.ID, userID); err != nil {
				return nil, fmt.Errorf(`store: unable to reconcile annotation #%d: %v`, a.ID, err)
			}

			a.StartOffset = int64(loc.Start)
			a.EndOffset = int64(loc.End)
			a.Status = model.AnnotationStatusActive
			a.ContentVersion = currentVersion

		case annotation.StatusPending:
			if a.Status == model.AnnotationStatusPending {
				continue
			}

			if _, err := s.db.Exec(`
				UPDATE entry_annotations
				SET status=$1, updated_at=now()
				WHERE id=$2 AND user_id=$3
			`, model.AnnotationStatusPending, a.ID, userID); err != nil {
				return nil, fmt.Errorf(`store: unable to mark annotation #%d pending: %v`, a.ID, err)
			}
			a.Status = model.AnnotationStatusPending
		}
	}

	return s.ListAnnotationsByEntry(userID, entryID)
}
