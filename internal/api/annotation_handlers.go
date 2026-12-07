// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api // import "miniflux.app/v2/internal/api"

import (
	json_parser "encoding/json"
	"errors"
	"net/http"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// annotationsResponse is the owner-only payload for an entry's private
// annotations. It is never embedded in entry lists, search results or shares.
type annotationsResponse struct {
	Annotations model.Annotations `json:"annotations"`
}

// getEntryAnnotationsHandler returns the authenticated user's private
// annotations for one entry. The anchors are reconciled against the current
// body first, so relocated/pending statuses are persisted and returned.
func (h *handler) getEntryAnnotationsHandler(w http.ResponseWriter, r *http.Request) {
	entryID := request.RouteInt64Param(r, "entryID")
	if entryID == 0 {
		response.JSONBadRequest(w, r, errors.New("invalid entry ID"))
		return
	}

	annotations, err := h.store.ReconcileEntryAnnotations(request.UserID(r), entryID)
	if errors.Is(err, storage.ErrEntryNotFound) {
		response.JSONNotFound(w, r)
		return
	}
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}

	response.JSON(w, r, &annotationsResponse{Annotations: annotations})
}

// createEntryAnnotationHandler creates a private highlight + note for an entry.
// The server anchors the quote in the stored body and persists the article
// version, text range and quote checksum.
func (h *handler) createEntryAnnotationHandler(w http.ResponseWriter, r *http.Request) {
	entryID := request.RouteInt64Param(r, "entryID")
	if entryID == 0 {
		response.JSONBadRequest(w, r, errors.New("invalid entry ID"))
		return
	}

	var creationRequest model.AnnotationCreationRequest
	if err := json_parser.NewDecoder(r.Body).Decode(&creationRequest); err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}
	if err := creationRequest.Validate(); err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}

	annotationRecord, err := h.store.CreateAnnotation(request.UserID(r), entryID, &creationRequest)
	switch {
	case errors.Is(err, storage.ErrEntryNotFound):
		response.JSONNotFound(w, r)
		return
	case errors.Is(err, storage.ErrAnnotationQuoteNotInBody):
		response.JSONBadRequest(w, r, err)
		return
	case err != nil:
		response.JSONServerError(w, r, err)
		return
	}

	response.JSONCreated(w, r, annotationRecord)
}

// updateAnnotationHandler updates the private note with an optimistic version
// condition. A stale version yields 409 Conflict and the current record so the
// client can refresh and merge.
func (h *handler) updateAnnotationHandler(w http.ResponseWriter, r *http.Request) {
	annotationID := request.RouteInt64Param(r, "annotationID")
	if annotationID == 0 {
		response.JSONBadRequest(w, r, errors.New("invalid annotation ID"))
		return
	}

	var updateRequest model.AnnotationUpdateRequest
	if err := json_parser.NewDecoder(r.Body).Decode(&updateRequest); err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}
	if err := updateRequest.Validate(); err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}

	note := ""
	if updateRequest.Note != nil {
		note = *updateRequest.Note
	}

	updated, err := h.store.UpdateAnnotationNote(request.UserID(r), annotationID, updateRequest.Version, note)
	switch {
	case errors.Is(err, storage.ErrAnnotationNotFound):
		response.JSONNotFound(w, r)
		return
	case errors.Is(err, storage.ErrAnnotationVersionConflict):
		response.JSONConflict(w, r, err)
		return
	case err != nil:
		response.JSONServerError(w, r, err)
		return
	}

	response.JSON(w, r, updated)
}

// deleteAnnotationHandler removes one private annotation.
func (h *handler) deleteAnnotationHandler(w http.ResponseWriter, r *http.Request) {
	annotationID := request.RouteInt64Param(r, "annotationID")
	if annotationID == 0 {
		response.JSONBadRequest(w, r, errors.New("invalid annotation ID"))
		return
	}

	if err := h.store.DeleteAnnotation(request.UserID(r), annotationID); err != nil {
		if errors.Is(err, storage.ErrAnnotationNotFound) {
			response.JSONNotFound(w, r)
			return
		}
		response.JSONServerError(w, r, err)
		return
	}

	response.NoContent(w, r)
}
