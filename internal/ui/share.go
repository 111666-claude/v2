// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/storage"
	"miniflux.app/v2/internal/validator"

	"miniflux.app/v2/internal/ui/view"
)

func (h *handler) createSharedEntry(w http.ResponseWriter, r *http.Request) {
	entryID := request.RouteInt64Param(r, "entryID")

	// The expiration field is optional. An empty value means no expiration.
	var expiresAt *time.Time
	if value := strings.TrimSpace(r.FormValue("expires_at")); value != "" {
		user, err := h.store.UserByID(request.UserID(r))
		if err != nil {
			response.HTMLServerError(w, r, err)
			return
		}

		parsed, err := parseShareExpiration(value, user.Timezone)
		if err != nil {
			response.HTMLBadRequest(w, r, err)
			return
		}
		if err := validator.ValidateShareExpiration(parsed, h.store.Now()); err != nil {
			response.HTMLBadRequest(w, r, err)
			return
		}
		expiresAt = &parsed
	}

	shareCode, _, _, err := h.store.EntryShareCodeWithExpiration(request.UserID(r), entryID, expiresAt)
	if errors.Is(err, storage.ErrEntryNotFound) {
		response.HTMLNotFound(w, r)
		return
	} else if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	response.HTMLRedirect(w, r, h.routePath("/share/%s", shareCode))
}

// parseShareExpiration reads an expiration submitted by the entry page.
// Browsers send datetime-local values without a timezone, which are interpreted
// in the user's timezone. An RFC 3339 value with an explicit offset is accepted
// too, so that API clients and scripts can reuse the same form field.
func parseShareExpiration(value, userTimezone string) (time.Time, error) {
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed, nil
	}

	location := time.UTC
	if userTimezone != "" {
		if userLocation, err := time.LoadLocation(userTimezone); err == nil {
			location = userLocation
		}
	}

	parsed, err := time.ParseInLocation("2006-01-02T15:04", value, location)
	if err != nil {
		return time.Time{}, errors.New("invalid share expiration date, expected a date and time")
	}
	return parsed, nil
}

func (h *handler) unshareEntry(w http.ResponseWriter, r *http.Request) {
	entryID := request.RouteInt64Param(r, "entryID")
	err := h.store.UnshareEntry(request.UserID(r), entryID)
	if errors.Is(err, storage.ErrEntryNotFound) {
		response.HTMLNotFound(w, r)
		return
	} else if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	response.HTMLRedirect(w, r, h.routePath("/shares"))
}

func (h *handler) sharedEntry(w http.ResponseWriter, r *http.Request) {
	shareCode := request.RouteStringParam(r, "shareCode")
	if shareCode == "" {
		response.HTMLNotFound(w, r)
		return
	}

	// Expired share links must be unreachable, exactly like revoked ones.
	entry, err := h.store.NewAnonymousQueryBuilder().
		WithActiveShareCode(shareCode, h.store.Now()).
		GetEntry()
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	if entry == nil {
		response.HTMLNotFound(w, r)
		return
	}

	// The page still depends on the visitor's theme and language, so it must
	// never be stored by shared caches.
	view := view.NewPublic(h.tpl, r)
	view.Set("entry", entry)
	view.HTML(w, r, "entry")
}
