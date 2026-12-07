// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package response // import "miniflux.app/v2/internal/http/response"

import (
	"log/slog"
	"net/http"

	"miniflux.app/v2/internal/http/request"
)

// JSONConflict sends a 409 Conflict JSON response, used when a conditional
// update (for example an optimistic annotation version) does not match the
// current stored state.
func JSONConflict(w http.ResponseWriter, r *http.Request, err error) {
	slog.Warn(http.StatusText(http.StatusConflict),
		slog.Any("error", err),
		slog.String("client_ip", request.ClientIP(r)),
		slog.Group("request",
			slog.String("method", r.Method),
			slog.String("uri", r.URL.Path),
			slog.String("user_agent", r.UserAgent()),
		),
	)

	NewBuilder(w, r).
		WithStatus(http.StatusConflict).
		WithHeader("Content-Type", jsonContentTypeHeader).
		WithBodyAsBytes(generateJSONError(err)).
		Write()
}
