// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	"errors"
	"net/http"
	"strconv"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/model"
	feedHandler "miniflux.app/v2/internal/reader/handler"
)

// errInvalidDuplicateCategory is returned when the duplication form is
// submitted without a valid target category.
var errInvalidDuplicateCategory = errors.New("ui: duplicate feed requires a valid target category")

// duplicateFeed creates an explicit, independent copy of a feed from the web
// UI. The copy is created in the selected category with an optional custom
// title; ordinary feed creation still rejects duplicate URLs.
func (h *handler) duplicateFeed(w http.ResponseWriter, r *http.Request) {
	userID := request.UserID(r)
	feedID := request.RouteInt64Param(r, "feedID")

	exists, err := h.store.FeedExists(userID, feedID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	if !exists {
		response.HTMLNotFound(w, r)
		return
	}

	categoryID, err := strconv.ParseInt(r.FormValue("category_id"), 10, 64)
	if err != nil || categoryID <= 0 {
		if err == nil {
			err = errInvalidDuplicateCategory
		}
		response.HTMLBadRequest(w, r, err)
		return
	}
	duplicationRequest := &model.FeedDuplicationRequest{
		CategoryID: categoryID,
		Title:      r.FormValue("title"),
	}

	duplicateFeed, localizedError := feedHandler.DuplicateFeed(h.store, userID, feedID, duplicationRequest)
	if localizedError != nil {
		response.HTMLServerError(w, r, localizedError.Error())
		return
	}

	// Send the user to the new subscription so they can adjust its rules.
	response.HTMLRedirect(w, r, h.routePath("/feed/%d/edit", duplicateFeed.ID))
}
