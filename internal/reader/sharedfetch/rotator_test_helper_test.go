// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sharedfetch

import "miniflux.app/v2/internal/proxyrotator"

// newRotator returns a rotator backed by the given proxy URL.
func newRotator(proxyURL string) (*proxyrotator.ProxyRotator, error) {
	return proxyrotator.NewProxyRotator([]string{proxyURL})
}
