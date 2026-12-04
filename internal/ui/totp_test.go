// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/ui/form"
)

func TestTwoFactorRouteIsPublic(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		r := httptest.NewRequest(method, "/two-factor", strings.NewReader("code=123456"))
		if !isPublicRoute(r) {
			t.Errorf("%s /two-factor must be a public route (the session is not authenticated yet)", method)
		}
	}

	// The enrollment and management routes require an authenticated session.
	for _, path := range []string{"/authentication/totp/setup", "/authentication/totp/qr", "/authentication/totp/disable"} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if isPublicRoute(r) {
			t.Errorf("%s must not be a public route", path)
		}
	}
}

func TestTOTPCodeFormValidation(t *testing.T) {
	scenarios := []struct {
		name    string
		code    string
		wantErr bool
	}{
		{"valid six digits", "123456", false},
		{"spaced code", "123 456", false},
		{"empty", "", true},
		{"too short", "12345", true},
		{"too long", "1234567", true},
		{"non digits", "abcdef", true},
	}

	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/two-factor", strings.NewReader("code="+scenario.code))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			f := form.NewTOTPCodeForm(r)
			err := f.Validate()
			if (err != nil) != scenario.wantErr {
				t.Fatalf("Validate(%q) error = %v, wantErr=%v", scenario.code, err, scenario.wantErr)
			}
		})
	}
}

func TestTOTPSessionStateLifecycle(t *testing.T) {
	session, _ := model.NewWebSession("test-agent", "127.0.0.1")

	if session.TOTPLogin() != nil || session.TOTPSetup() != nil {
		t.Fatal("new session must not carry TOTP state")
	}

	challenge := &model.TOTPLoginState{UserID: 42, Username: "alice", ExpiresAt: time.Now().Add(time.Minute)}
	session.SetTOTPLogin(challenge)
	if got := session.TOTPLogin(); got == nil || got.UserID != 42 || got.Username != "alice" {
		t.Fatalf("TOTP login state not stored: %+v", got)
	}

	// Consuming the setup state clears it once.
	setup := &model.TOTPSetupState{Secret: "SECRET", ExpiresAt: time.Now().Add(time.Minute)}
	session.SetTOTPSetup(setup)
	if consumed := session.ConsumeTOTPSetup(); consumed == nil || consumed.Secret != "SECRET" {
		t.Fatal("ConsumeTOTPSetup should return the pending state")
	}
	if session.TOTPSetup() != nil {
		t.Fatal("ConsumeTOTPSetup must clear the state")
	}

	session.ClearTOTPLogin()
	if session.TOTPLogin() != nil {
		t.Fatal("ClearTOTPLogin must clear the challenge")
	}
}
