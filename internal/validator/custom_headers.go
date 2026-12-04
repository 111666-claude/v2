// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package validator // import "miniflux.app/v2/internal/validator"

import (
	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/model"
)

// ValidateCustomHeaders makes sure per-feed custom request headers are well
// formed and do not contain header injection or client-managed headers.
func ValidateCustomHeaders(headers model.CustomHeaders) *locale.LocalizedError {
	if _, err := model.NormalizeCustomHeaders(headers); err != nil {
		return locale.NewLocalizedError("error.invalid_custom_headers", err.Error())
	}
	return nil
}
