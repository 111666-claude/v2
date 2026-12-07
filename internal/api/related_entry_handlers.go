// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api // import "miniflux.app/v2/internal/api"

import (
	"errors"
	"net/http"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/mediaproxy"
	"miniflux.app/v2/internal/related"
)

// getRelatedEntriesHandler returns entries from the authenticated user's
// subscriptions that discuss the same topic as the entry identified by
// entryID. Ranking is deterministic title/tag similarity with publication
// time decay and an ascending ID tiebreak.
func (h *handler) getRelatedEntriesHandler(w http.ResponseWriter, r *http.Request) {
	entryID := request.RouteInt64Param(r, "entryID")
	if entryID == 0 {
		response.JSONBadRequest(w, r, errors.New("invalid entry ID"))
		return
	}

	limit := request.QueryIntParam(r, "limit", related.DefaultLimit)

	entries, err := h.store.RelatedEntries(request.UserID(r), entryID, limit)
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}

	if entries == nil {
		response.JSONNotFound(w, r)
		return
	}

	for i := range entries {
		entries[i].Content = mediaproxy.RewriteDocumentWithAbsoluteProxyURL(entries[i].Content)
		entries[i].Enclosures.ProxifyEnclosureURL(config.Opts.MediaProxyMode(), config.Opts.MediaProxyResourceTypes())
	}

	response.JSON(w, r, &entriesResponse{Total: len(entries), Entries: entries})
}
