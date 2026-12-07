// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package model // import "miniflux.app/v2/internal/model"

import (
	"strings"
	"time"
)

// Annotation visibility statuses. A pending annotation is still returned to
// its owner but the client must render it as "needs confirmation" because the
// anchor could not be accurately relocated in the current article body.
const (
	AnnotationStatusActive  = "active"
	AnnotationStatusPending = "pending"
)

// Annotation is a user-private quoted fragment with an optional note attached
// to a single entry. Annotations are scoped by (UserID, EntryID) and are never
// embedded in entry, search or share responses.
type Annotation struct {
	ID             int64  `json:"id"`
	UserID         int64  `json:"user_id"`
	EntryID        int64  `json:"entry_id"`
	Quote          string `json:"quote"`
	Note           string `json:"note"`
	ContentVersion string `json:"content_version"`
	QuoteChecksum  string `json:"quote_checksum"`
	StartOffset    int64  `json:"start_offset"`
	EndOffset      int64  `json:"end_offset"`
	PrefixContext  string `json:"prefix_context"`
	SuffixContext  string `json:"suffix_context"`
	Status         string `json:"status"`
	// Version is the optimistic concurrency token for note edits. Every
	// conditional update must supply the version the client last observed.
	Version   int64     `json:"version"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Annotations is a list of annotations.
type Annotations []*Annotation

// AnnotationCreationRequest is the payload used to create a private highlight.
// Start/End are optional client hints into the text the user selected; the
// server recomputes the authoritative range and checksum from the stored
// article body.
type AnnotationCreationRequest struct {
	Quote string `json:"quote"`
	Note  string `json:"note"`
	Start int64  `json:"start"`
	End   int64  `json:"end"`
}

// AnnotationUpdateRequest is the payload for a concurrent-safe note edit.
// Version is mandatory and must match the stored version.
type AnnotationUpdateRequest struct {
	Note    *string `json:"note"`
	Version int64   `json:"version"`
}

// Validate returns a validation error for creation. The API layer maps the
// returned error to a 400 response.
func (r *AnnotationCreationRequest) Validate() error {
	if strings.TrimSpace(r.Quote) == "" {
		return ErrAnnotationQuoteRequired
	}
	if len([]rune(r.Quote)) > MaxAnnotationQuoteLength {
		return ErrAnnotationQuoteTooLong
	}
	if len([]rune(r.Note)) > MaxAnnotationNoteLength {
		return ErrAnnotationNoteTooLong
	}
	if r.Start < 0 || r.End < 0 || (r.Start != 0 && r.End <= r.Start) || (r.End != 0 && r.Start > r.End) {
		return ErrAnnotationRangeInvalid
	}
	return nil
}

// Validate checks the optimistic version and the note length.
func (r *AnnotationUpdateRequest) Validate() error {
	if r.Version <= 0 {
		return ErrAnnotationVersionRequired
	}
	if r.Note != nil && len([]rune(*r.Note)) > MaxAnnotationNoteLength {
		return ErrAnnotationNoteTooLong
	}
	return nil
}

// MaxAnnotationQuoteLength limits the quoted fragment to a few sentences.
const MaxAnnotationQuoteLength = 2000

// MaxAnnotationNoteLength limits the private note attached to a highlight.
const MaxAnnotationNoteLength = 10000

// Annotation validation errors.
var (
	ErrAnnotationQuoteRequired   = newAnnotationError("annotation: quote is required")
	ErrAnnotationQuoteTooLong    = newAnnotationError("annotation: quote is too long")
	ErrAnnotationNoteTooLong     = newAnnotationError("annotation: note is too long")
	ErrAnnotationRangeInvalid    = newAnnotationError("annotation: invalid text range")
	ErrAnnotationVersionRequired = newAnnotationError("annotation: version is required for concurrent edits")
)

type annotationError string

func (e annotationError) Error() string { return string(e) }

func newAnnotationError(message string) error { return annotationError(message) }
