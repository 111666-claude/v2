// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	"errors"
	"log/slog"
	"net/http"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/locale"
)

// resetUserTOTP lets an administrator recover an account whose user lost
// their authenticator device: it removes the TOTP seed (and all failure
// state) and revokes every web session of the target user, so the account
// can immediately sign in with its password and enroll TOTP again. The
// plaintext seed is never exposed through any API.
func (h *handler) resetUserTOTP(w http.ResponseWriter, r *http.Request) {
	loggedUser, err := h.store.UserByID(request.UserID(r))
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	if !loggedUser.IsAdmin {
		response.HTMLForbidden(w, r)
		return
	}

	userID := request.RouteInt64Param(r, "userID")
	targetUser, err := h.store.UserByID(userID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	if targetUser == nil {
		response.HTMLNotFound(w, r)
		return
	}

	// Administrators manage other users from the user edit page; resetting
	// their own second factor is done from the authentication settings page.
	if targetUser.ID == loggedUser.ID {
		response.HTMLBadRequest(w, r, errors.New("use the authentication settings page to disable your own TOTP"))
		return
	}

	if err := h.store.ClearUserTOTPSecret(targetUser.ID); err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	if err := h.store.RemoveUserWebSessionsExcept(targetUser.ID, ""); err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	request.WebSession(r).SetSuccessMessage(
		locale.NewPrinter(loggedUser.Language).Printf("page.settings.totp.reset_success", targetUser.Username),
	)

	slog.Info("Administrator reset TOTP for user",
		slog.String("client_ip", request.ClientIP(r)),
		slog.String("admin_username", loggedUser.Username),
		slog.Int64("admin_user_id", loggedUser.ID),
		slog.Int64("target_user_id", targetUser.ID),
		slog.String("target_username", targetUser.Username),
	)

	response.HTMLRedirect(w, r, h.routePath("/users/%d/edit", targetUser.ID))
}
