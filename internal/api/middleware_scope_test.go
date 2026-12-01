// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api // import "miniflux.app/v2/internal/api"

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/model"
)

// TestDenyReadOnlyScopeGuard exercises the route scope guard directly with the
// scope value placed in the request context exactly as validateAPIKeyAuth does.
func TestDenyReadOnlyScopeGuard(t *testing.T) {
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	})
	guard := newMiddleware(nil).denyReadOnlyScope(next)

	t.Run("read-only scope is rejected before the route handler", func(t *testing.T) {
		called = false

		req := httptest.NewRequest(http.MethodPut, "/v1/entries/1/star", nil)
		req = req.WithContext(context.WithValue(req.Context(), request.APIKeyScopeContextKey, model.APIKeyScopeReadOnly))

		recorder := httptest.NewRecorder()
		guard.ServeHTTP(recorder, req)

		if recorder.Code != http.StatusForbidden {
			t.Fatalf(`Expected 403 Forbidden, got %d (body: %s)`, recorder.Code, recorder.Body.String())
		}
		if called {
			t.Fatal(`The guarded route handler must not run for a read-only key`)
		}
	})

	for _, scope := range []string{model.APIKeyScopeReadWrite, ""} {
		name := "read-write scope passes"
		if scope == "" {
			name = "unset scope (Basic Auth / legacy context) passes"
		}
		t.Run(name, func(t *testing.T) {
			called = false

			req := httptest.NewRequest(http.MethodPut, "/v1/entries/1/star", nil)
			if scope != "" {
				req = req.WithContext(context.WithValue(req.Context(), request.APIKeyScopeContextKey, scope))
			}

			recorder := httptest.NewRecorder()
			guard.ServeHTTP(recorder, req)

			if recorder.Code != http.StatusNoContent {
				t.Fatalf(`Expected the handler to run and return 204, got %d (body: %s)`, recorder.Code, recorder.Body.String())
			}
			if !called {
				t.Fatal(`The guarded route handler should run for full-access principals`)
			}
		})
	}
}
