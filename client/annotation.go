// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package client // import "miniflux.app/v2/client"

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// Annotation statuses returned by the API.
const (
	AnnotationStatusActive  = "active"
	AnnotationStatusPending = "pending"
)

// Annotation is a user-private quote highlight with an optional note. It is
// only returned by the owner-only annotation endpoints; entry, search and
// share responses never contain it.
type Annotation struct {
	ID             int64     `json:"id"`
	UserID         int64     `json:"user_id"`
	EntryID        int64     `json:"entry_id"`
	Quote          string    `json:"quote"`
	Note           string    `json:"note"`
	ContentVersion string    `json:"content_version"`
	QuoteChecksum  string    `json:"quote_checksum"`
	StartOffset    int64     `json:"start_offset"`
	EndOffset      int64     `json:"end_offset"`
	PrefixContext  string    `json:"prefix_context"`
	SuffixContext  string    `json:"suffix_context"`
	Status         string    `json:"status"`
	Version        int64     `json:"version"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Annotations is a list of annotations.
type Annotations []*Annotation

// AnnotationCreationRequest creates a highlight. Start/End are optional
// client hints; the server recomputes the authoritative anchor.
type AnnotationCreationRequest struct {
	Quote string `json:"quote"`
	Note  string `json:"note"`
	Start int64  `json:"start,omitempty"`
	End   int64  `json:"end,omitempty"`
}

// AnnotationUpdateRequest updates the note with the observed optimistic
// version. A version mismatch results in an HTTP 409 response.
type AnnotationUpdateRequest struct {
	Note    *string `json:"note"`
	Version int64   `json:"version"`
}

type annotationsResponse struct {
	Annotations Annotations `json:"annotations"`
}

// EntryAnnotations returns the private annotations of one entry. The server
// reconciles anchors against the current body before returning them.
func (c *Client) EntryAnnotations(entryID int64) (Annotations, error) {
	ctx, cancel := withDefaultTimeout()
	defer cancel()
	return c.EntryAnnotationsContext(ctx, entryID)
}

// EntryAnnotationsContext returns the private annotations of one entry.
func (c *Client) EntryAnnotationsContext(ctx context.Context, entryID int64) (Annotations, error) {
	body, err := c.request.Get(ctx, fmt.Sprintf("/v1/entries/%d/annotations", entryID))
	if err != nil {
		return nil, err
	}
	defer body.Close()

	var response annotationsResponse
	if err := json.NewDecoder(body).Decode(&response); err != nil {
		return nil, fmt.Errorf("miniflux: response error (%v)", err)
	}
	return response.Annotations, nil
}

// CreateEntryAnnotation creates a private highlight and note on an entry.
func (c *Client) CreateEntryAnnotation(entryID int64, request *AnnotationCreationRequest) (*Annotation, error) {
	ctx, cancel := withDefaultTimeout()
	defer cancel()
	return c.CreateEntryAnnotationContext(ctx, entryID, request)
}

// CreateEntryAnnotationContext creates a private highlight and note on an entry.
func (c *Client) CreateEntryAnnotationContext(ctx context.Context, entryID int64, request *AnnotationCreationRequest) (*Annotation, error) {
	body, err := c.request.Post(ctx, fmt.Sprintf("/v1/entries/%d/annotations", entryID), request)
	if err != nil {
		return nil, err
	}
	defer body.Close()

	var annotation Annotation
	if err := json.NewDecoder(body).Decode(&annotation); err != nil {
		return nil, fmt.Errorf("miniflux: response error (%v)", err)
	}
	return &annotation, nil
}

// UpdateAnnotation updates the note of an annotation with a version condition.
func (c *Client) UpdateAnnotation(annotationID int64, request *AnnotationUpdateRequest) (*Annotation, error) {
	ctx, cancel := withDefaultTimeout()
	defer cancel()
	return c.UpdateAnnotationContext(ctx, annotationID, request)
}

// UpdateAnnotationContext updates the note of an annotation with a version condition.
func (c *Client) UpdateAnnotationContext(ctx context.Context, annotationID int64, request *AnnotationUpdateRequest) (*Annotation, error) {
	body, err := c.request.Put(ctx, fmt.Sprintf("/v1/annotations/%d", annotationID), request)
	if err != nil {
		return nil, err
	}
	defer body.Close()

	var annotation Annotation
	if err := json.NewDecoder(body).Decode(&annotation); err != nil {
		return nil, fmt.Errorf("miniflux: response error (%v)", err)
	}
	return &annotation, nil
}

// DeleteAnnotation deletes a private annotation.
func (c *Client) DeleteAnnotation(annotationID int64) error {
	ctx, cancel := withDefaultTimeout()
	defer cancel()
	return c.DeleteAnnotationContext(ctx, annotationID)
}

// DeleteAnnotationContext deletes a private annotation.
func (c *Client) DeleteAnnotationContext(ctx context.Context, annotationID int64) error {
	return c.request.Delete(ctx, fmt.Sprintf("/v1/annotations/%d", annotationID))
}
