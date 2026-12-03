// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package httpaction

import (
	"log/slog"
)

// Local audit service for the HTTP action integration. Every delivery
// attempt and every cross-user denial is recorded locally as a structured
// log entry (never sent to the remote endpoint), including the exact
// request payload and the response status code, so that deliveries are
// traceable and duplicates caused by retries are never silent.

// recordDelivery records one delivery attempt to the configured endpoint.
func recordDelivery(userID, entryID int64, idempotencyKey, method, target, requestPayload string, statusCode, attempt int, sendErr error) {
	attrs := []any{
		slog.String("audit", "http_action"),
		slog.String("event", "delivery_attempt"),
		slog.Int64("user_id", userID),
		slog.Int64("entry_id", entryID),
		slog.String("idempotency_key", idempotencyKey),
		slog.String("method", method),
		slog.String("target", target),
		slog.String("request_payload", requestPayload),
		slog.Int("status_code", statusCode),
		slog.Int("attempt", attempt),
	}

	if sendErr != nil {
		attrs = append(attrs, slog.Any("error", sendErr))
		slog.Warn("HTTP action delivery attempt failed", attrs...)
	} else {
		slog.Info("HTTP action delivery attempt completed", attrs...)
	}
}

// recordCrossUserDenial records a refused delivery of an entry that does
// not belong to the user who configured the action.
func recordCrossUserDenial(userID, entryID, entryUserID int64) {
	slog.Warn("HTTP action cross-user delivery denied",
		slog.String("audit", "http_action"),
		slog.String("event", "cross_user_denial"),
		slog.Int64("user_id", userID),
		slog.Int64("entry_id", entryID),
		slog.Int64("entry_owner_user_id", entryUserID),
	)
}
