// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	json_parser "encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// entryAnnotations loads the viewer's private annotations for the entry and
// reconciles their anchors against the current body. A failure returns an
// empty list so article rendering is never broken; the error is logged. The
// public share page never calls this.
func (h *handler) entryAnnotations(userID, entryID int64) model.Annotations {
	annotations, err := h.store.ReconcileEntryAnnotations(userID, entryID)
	if err != nil {
		slog.Warn("Unable to load entry annotations",
			slog.Int64("user_id", userID),
			slog.Int64("entry_id", entryID),
			slog.Any("error", err),
		)
		return model.Annotations{}
	}
	return annotations
}

// getEntryAnnotations serves the same owner-only annotation list to the
// entry page JavaScript after a create/edit/delete.
func (h *handler) getEntryAnnotations(w http.ResponseWriter, r *http.Request) {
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

	response.JSON(w, r, &annotationsViewResponse{Annotations: annotations})
}

// createEntryAnnotation creates a highlight from the selection widget.
func (h *handler) createEntryAnnotation(w http.ResponseWriter, r *http.Request) {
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

// updateAnnotation updates a note with the optimistic version condition.
func (h *handler) updateAnnotation(w http.ResponseWriter, r *http.Request) {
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

// deleteAnnotation removes an annotation from the entry page.
func (h *handler) deleteAnnotation(w http.ResponseWriter, r *http.Request) {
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

// annotationsViewResponse is the JSON shape used by the entry page scripts.
type annotationsViewResponse struct {
	Annotations model.Annotations `json:"annotations"`
}
