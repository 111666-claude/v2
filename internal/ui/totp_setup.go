// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/skip2/go-qrcode"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/totp"
	"miniflux.app/v2/internal/ui/form"
	"miniflux.app/v2/internal/ui/view"
)

const (
	// totpSetupChallengeTTL bounds how long a generated but unconfirmed
	// enrollment secret stays valid in the browser session.
	totpSetupChallengeTTL = 15 * time.Minute

	// totpLoginChallengeTTL bounds the password->TOTP two-step login
	// ceremony: the pending challenge expires and the user must sign in again.
	totpLoginChallengeTTL = 10 * time.Minute

	// totpMaxFailures is the number of wrong TOTP codes allowed for a user
	// before the verification is locked for totpLockoutDuration.
	totpMaxFailures = 5

	// totpLockoutDuration is how long TOTP verification stays locked after
	// totpMaxFailures consecutive wrong codes. An administrator reset clears it.
	totpLockoutDuration = 15 * time.Minute
)

// totpSetupView sets the common template parameters for the enrollment page.
func (h *handler) totpSetupView(w http.ResponseWriter, r *http.Request, user *model.User, setup *model.TOTPSetupState, codeForm *form.TOTPCodeForm) *view.View {
	uri := totp.ProvisioningURI(totp.Issuer, user.Username, setup.Secret)

	v := view.New(h.tpl, r)
	v.Set("menu", "settings")
	v.Set("user", user)
	navMetadata, _ := h.store.GetNavMetadata(user.ID)
	v.Set("countUnread", navMetadata.CountUnread)
	v.Set("countErrorFeeds", navMetadata.CountErrorFeeds)
	v.Set("form", codeForm)
	v.Set("totpSecret", setup.Secret)
	v.Set("otpauthURL", uri)
	v.Set("qrURL", h.routePath("/authentication/totp/qr"))
	return v
}

// showTOTPSetupPage renders the TOTP enrollment page. A fresh secret is
// generated on the first GET and kept in the session until confirmed.
func (h *handler) showTOTPSetupPage(w http.ResponseWriter, r *http.Request) {
	if config.Opts.DisableLocalAuth() {
		response.HTMLForbidden(w, r)
		return
	}

	user, err := h.store.UserByID(request.UserID(r))
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	hasPassword, err := h.store.HasPassword(user.ID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	if !hasPassword {
		// TOTP protects the local password login; accounts without a
		// password (OAuth2 only) have no password step to protect.
		response.HTMLRedirect(w, r, h.routePath("/authentication"))
		return
	}

	session := request.WebSession(r)
	setup := session.TOTPSetup()
	if setup == nil || time.Now().After(setup.ExpiresAt) {
		secret, err := totp.GenerateSecret()
		if err != nil {
			response.HTMLServerError(w, r, err)
			return
		}
		now := time.Now().UTC()
		setup = &model.TOTPSetupState{
			Secret:    secret,
			CreatedAt: now,
			ExpiresAt: now.Add(totpSetupChallengeTTL),
		}
		session.SetTOTPSetup(setup)
	}

	h.totpSetupView(w, r, user, setup, &form.TOTPCodeForm{}).HTML(w, r, "totp_setup")
}

// showTOTPQrCode renders the QR code encoding the pending enrollment URI as a
// PNG image. The secret only ever exists in the server-side session state.
func (h *handler) showTOTPQrCode(w http.ResponseWriter, r *http.Request) {
	session := request.WebSession(r)
	setup := session.TOTPSetup()
	if setup == nil || time.Now().After(setup.ExpiresAt) {
		response.HTMLNotFound(w, r)
		return
	}

	user, err := h.store.UserByID(request.UserID(r))
	if err != nil || user == nil {
		response.HTMLServerError(w, r, err)
		return
	}

	uri := totp.ProvisioningURI(totp.Issuer, user.Username, setup.Secret)
	png, err := qrcode.Encode(uri, qrcode.Medium, 256)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(png)
}

// confirmTOTPSetup validates the first code against the pending secret and
// only then persists the seed, completing voluntary enrollment.
func (h *handler) confirmTOTPSetup(w http.ResponseWriter, r *http.Request) {
	if config.Opts.DisableLocalAuth() {
		response.HTMLForbidden(w, r)
		return
	}

	user, err := h.store.UserByID(request.UserID(r))
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	session := request.WebSession(r)
	setup := session.TOTPSetup()
	codeForm := form.NewTOTPCodeForm(r)

	if setup == nil || time.Now().After(setup.ExpiresAt) {
		session.ConsumeTOTPSetup()
		session.SetErrorMessage(locale.NewPrinter(session.Language()).Printf("page.totp.setup.expired"))
		response.HTMLRedirect(w, r, h.routePath("/authentication/totp/setup"))
		return
	}

	v := h.totpSetupView(w, r, user, setup, codeForm)

	if validationErr := codeForm.Validate(); validationErr != nil {
		v.Set("errorMessage", validationErr.Translate(user.Language))
		v.HTML(w, r, "totp_setup")
		return
	}

	if _, ok := totp.Validate(setup.Secret, codeForm.Code, time.Now()); !ok {
		slog.Warn("TOTP enrollment confirmation failed",
			slog.Bool("authentication_failed", true),
			slog.String("client_ip", request.ClientIP(r)),
			slog.String("user_agent", r.UserAgent()),
			slog.Int64("user_id", user.ID),
			slog.String("username", user.Username),
		)
		v.Set("errorMessage", locale.NewLocalizedError("page.settings.totp.setup.invalid_code").Translate(user.Language))
		v.HTML(w, r, "totp_setup")
		return
	}

	if err := h.store.SetUserTOTPSecret(user.ID, setup.Secret); err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	// Enrollment succeeds: drop the pending secret. The current session and
	// all pre-existing web sessions remain valid (TOTP gates new password
	// logins only); API keys are untouched.
	session.ConsumeTOTPSetup()
	session.SetSuccessMessage(locale.NewPrinter(session.Language()).Printf("page.settings.totp.enabled_success"))

	slog.Info("User enabled TOTP two-factor authentication",
		slog.Bool("authentication_successful", true),
		slog.String("client_ip", request.ClientIP(r)),
		slog.String("user_agent", r.UserAgent()),
		slog.Int64("user_id", user.ID),
		slog.String("username", user.Username),
	)

	response.HTMLRedirect(w, r, h.routePath("/authentication"))
}

// disableTOTP turns off TOTP for the logged-in user from the settings page.
func (h *handler) disableTOTP(w http.ResponseWriter, r *http.Request) {
	user, err := h.store.UserByID(request.UserID(r))
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	if err := h.store.ClearUserTOTPSecret(user.ID); err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	request.WebSession(r).SetSuccessMessage(
		locale.NewPrinter(request.WebSession(r).Language()).Printf("page.settings.totp.disabled_success"),
	)

	slog.Info("User disabled TOTP two-factor authentication",
		slog.String("client_ip", request.ClientIP(r)),
		slog.Int64("user_id", user.ID),
		slog.String("username", user.Username),
	)

	response.HTMLRedirect(w, r, h.routePath("/authentication"))
}
