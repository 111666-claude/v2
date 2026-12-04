// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	"log/slog"
	"net/http"
	"time"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/totp"
	"miniflux.app/v2/internal/ui/form"
	"miniflux.app/v2/internal/ui/view"
	"miniflux.app/v2/internal/urllib"
)

// showTwoFactorPage renders the TOTP code entry page after the password step
// of a TOTP-protected login succeeded.
func (h *handler) showTwoFactorPage(w http.ResponseWriter, r *http.Request) {
	session := request.WebSession(r)
	challenge := session.TOTPLogin()

	if challenge == nil || time.Now().After(challenge.ExpiresAt) {
		if challenge != nil {
			session.ClearTOTPLogin()
			session.SetErrorMessage(locale.NewPrinter(session.Language()).Printf("page.two_factor.session_expired"))
		}
		response.HTMLRedirect(w, r, h.basePath+"/")
		return
	}

	v := view.New(h.tpl, r)
	v.Set("username", challenge.Username)
	v.Set("form", &form.TOTPCodeForm{})
	v.Set("remainingAttempts", 0)
	v.HTML(w, r, "two_factor")
}

// checkTwoFactor verifies the TOTP code submitted on the second login step.
// The password was already checked by checkLogin; this handler only completes
// authentication when the code is valid, fresh (no replay) and the user is not
// locked out after too many failures.
func (h *handler) checkTwoFactor(w http.ResponseWriter, r *http.Request) {
	clientIP := request.ClientIP(r)
	session := request.WebSession(r)
	challenge := session.TOTPLogin()
	codeForm := form.NewTOTPCodeForm(r)

	v := view.New(h.tpl, r)
	v.Set("form", codeForm)

	if challenge == nil || time.Now().After(challenge.ExpiresAt) {
		session.ClearTOTPLogin()
		session.SetErrorMessage(locale.NewPrinter(session.Language()).Printf("page.two_factor.session_expired"))
		response.HTMLRedirect(w, r, h.basePath+"/")
		return
	}
	v.Set("username", challenge.Username)

	user, err := h.store.UserByID(challenge.UserID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	if user == nil || !user.TOTPEnabled {
		// The account was reset (e.g. by an administrator) while the
		// challenge was pending: restart the login at the password step.
		session.ClearTOTPLogin()
		session.SetErrorMessage(locale.NewPrinter(session.Language()).Printf("page.two_factor.reset"))
		response.HTMLRedirect(w, r, h.basePath+"/")
		return
	}

	translate := func(key string) string {
		return locale.NewLocalizedError(key).Translate(user.Language)
	}

	renderFailure := func(status int, messageKey string, remaining int) {
		v.Set("errorMessage", translate(messageKey))
		v.Set("remainingAttempts", remaining)
		v.HTMLStatus(w, r, "two_factor", status)
	}

	// Persistent per-user lockout: wrong attempts survive restarting the
	// password step because the counter lives on the user row.
	if user.TOTPLockedUntil != nil && user.TOTPLockedUntil.After(time.Now()) {
		slog.Warn("TOTP login rejected: account temporarily locked",
			slog.Bool("authentication_failed", true),
			slog.String("client_ip", clientIP),
			slog.String("user_agent", r.UserAgent()),
			slog.Int64("user_id", user.ID),
			slog.String("username", user.Username),
		)
		renderFailure(http.StatusTooManyRequests, "page.two_factor.too_many_attempts", 0)
		return
	}

	if validationErr := codeForm.Validate(); validationErr != nil {
		v.Set("errorMessage", validationErr.Translate(user.Language))
		v.HTML(w, r, "two_factor")
		return
	}

	counter, ok := totp.ValidateFresh(user.TOTPSecret, codeForm.Code, time.Now(), user.TOTPLastCounter)
	if !ok {
		failureCount, lockedUntil, recordErr := h.store.RecordTOTPFailure(user.ID, totpMaxFailures, totpLockoutDuration)
		if recordErr != nil {
			response.HTMLServerError(w, r, recordErr)
			return
		}

		replay := false
		if matched, valid := totp.Validate(user.TOTPSecret, codeForm.Code, time.Now()); valid && matched <= user.TOTPLastCounter {
			replay = true
		}

		slog.Warn("TOTP verification failed",
			slog.Bool("authentication_failed", true),
			slog.String("client_ip", clientIP),
			slog.String("user_agent", r.UserAgent()),
			slog.Int64("user_id", user.ID),
			slog.String("username", user.Username),
			slog.Bool("totp_replay", replay),
			slog.Int("totp_failure_count", failureCount),
		)

		if lockedUntil != nil {
			renderFailure(http.StatusTooManyRequests, "page.two_factor.too_many_attempts", 0)
			return
		}

		remaining := totpMaxFailures - failureCount
		if remaining < 0 {
			remaining = 0
		}
		renderFailure(http.StatusOK, "page.two_factor.invalid_code", remaining)
		return
	}

	// Atomically consume the counter so the same code cannot be used again,
	// including by a concurrent request.
	confirmed, err := h.store.ConfirmUserTOTPLogin(user.ID, counter)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	if !confirmed {
		slog.Warn("TOTP login rejected: code counter already consumed",
			slog.Bool("authentication_failed", true),
			slog.String("client_ip", clientIP),
			slog.Int64("user_id", user.ID),
			slog.Int64("totp_counter", counter),
		)
		renderFailure(http.StatusOK, "page.two_factor.invalid_code", 0)
		return
	}

	session.ClearTOTPLogin()

	if err := h.store.SetLastLogin(user.ID); err != nil {
		slog.Warn("Unable to update last login date",
			slog.Int64("user_id", user.ID),
			slog.Any("error", err),
		)
	}

	slog.Info("User authenticated successfully with password and TOTP",
		slog.Bool("authentication_successful", true),
		slog.String("client_ip", clientIP),
		slog.String("user_agent", r.UserAgent()),
		slog.Int64("user_id", user.ID),
		slog.String("username", user.Username),
	)

	if err := authenticateWebSession(w, r, h.store, user); err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	if challenge.RedirectURL != "" && urllib.IsRelativePath(challenge.RedirectURL) {
		response.HTMLRedirect(w, r, challenge.RedirectURL)
		return
	}
	response.HTMLRedirect(w, r, h.basePath+"/"+user.DefaultHomePage)
}
