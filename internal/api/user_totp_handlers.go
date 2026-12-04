// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api // import "miniflux.app/v2/internal/api"

import (
	"errors"
	"log/slog"
	"net/http"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
)

// resetUserTOTPHandler lets an administrator recover an account whose user
// lost their authenticator device through the API. It clears the TOTP seed
// and lockout state and revokes the target user's web sessions. The TOTP
// seed is never returned by any API endpoint.
func (h *handler) resetUserTOTPHandler(w http.ResponseWriter, r *http.Request) {
	if !request.IsAdminUser(r) {
		response.JSONForbidden(w, r)
		return
	}

	userID := request.RouteInt64Param(r, "userID")
	if userID == 0 {
		response.JSONBadRequest(w, r, errors.New("invalid user ID"))
		return
	}

	targetUser, err := h.store.UserByID(userID)
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}
	if targetUser == nil {
		response.JSONNotFound(w, r)
		return
	}

	if err := h.store.ClearUserTOTPSecret(targetUser.ID); err != nil {
		response.JSONServerError(w, r, err)
		return
	}

	if err := h.store.RemoveUserWebSessionsExcept(targetUser.ID, ""); err != nil {
		response.JSONServerError(w, r, err)
		return
	}

	slog.Info("[API] Administrator reset TOTP for user",
		slog.String("client_ip", request.ClientIP(r)),
		slog.Int64("admin_user_id", request.UserID(r)),
		slog.Int64("target_user_id", targetUser.ID),
		slog.String("target_username", targetUser.Username),
	)

	response.NoContent(w, r)
}
