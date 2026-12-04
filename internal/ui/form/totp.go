// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package form // import "miniflux.app/v2/internal/ui/form"

import (
	"net/http"
	"strings"

	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/totp"
)

// TOTPCodeForm represents the 6-digit code submitted on the TOTP
// enrollment confirmation page or on the two-factor login page.
type TOTPCodeForm struct {
	Code string
}

// Validate checks the code shape. Cryptographic validation against the
// secret happens in the handler because it needs the stored/pending seed
// and the current time.
func (f *TOTPCodeForm) Validate() *locale.LocalizedError {
	if totp.NormalizeCode(f.Code) == "" {
		return locale.NewLocalizedError("error.fields_mandatory")
	}
	if !totp.IsValidCode(f.Code) {
		return locale.NewLocalizedError("error.totp_code_invalid_format")
	}
	return nil
}

// NewTOTPCodeForm returns a new TOTPCodeForm populated from the request.
func NewTOTPCodeForm(r *http.Request) *TOTPCodeForm {
	return &TOTPCodeForm{
		Code: strings.TrimSpace(r.FormValue("code")),
	}
}
