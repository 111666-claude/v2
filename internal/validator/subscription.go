// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package validator // import "miniflux.app/v2/internal/validator"

import (
	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/urllib"
)

// ValidateSubscriptionDiscovery validates subscription discovery requests.
func ValidateSubscriptionDiscovery(request *model.SubscriptionDiscoveryRequest) *locale.LocalizedError {
	if !urllib.IsAbsoluteURL(request.URL) {
		return locale.NewLocalizedError("error.invalid_site_url")
	}

	if request.ProxyURL != "" && !urllib.IsValidProxyURL(request.ProxyURL) {
		return locale.NewLocalizedError("error.invalid_feed_proxy_url")
	}

	if request.IPAddressFamily != "" && !IsValidIPAddressFamily(request.IPAddressFamily) {
		return locale.NewLocalizedError("error.invalid_ip_address_family")
	}

	return nil
}

// IsValidIPAddressFamily reports whether value is one of the supported
// per-feed address family selectors. The empty value (automatic) is accepted
// by callers before invoking this check.
func IsValidIPAddressFamily(value string) bool {
	switch value {
	case "auto", "ipv4", "ipv6":
		return true
	default:
		return false
	}
}
