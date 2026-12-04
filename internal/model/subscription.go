// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package model // import "miniflux.app/v2/internal/model"

// SubscriptionDiscoveryRequest represents a request to discover subscriptions.
type SubscriptionDiscoveryRequest struct {
	URL                         string        `json:"url"`
	UserAgent                   string        `json:"user_agent"`
	Cookie                      string        `json:"cookie"`
	Username                    string        `json:"username"`
	Password                    string        `json:"password"`
	CustomHeaders               CustomHeaders `json:"custom_headers"`
	Headers                     CustomHeaders `json:"headers"`
	RequestHeaders              CustomHeaders `json:"request_headers"`
	HTTPHeaders                 CustomHeaders `json:"http_headers"`
	ProxyURL                    string        `json:"proxy_url"`
	FetchViaProxy               bool          `json:"fetch_via_proxy"`
	AllowSelfSignedCertificates bool          `json:"allow_self_signed_certificates"`
	DisableHTTP2                bool          `json:"disable_http2"`
}

// EffectiveCustomHeaders returns the configured custom headers, falling back
// to the accepted JSON aliases when custom_headers is empty.
func (r *SubscriptionDiscoveryRequest) EffectiveCustomHeaders() CustomHeaders {
	if len(r.CustomHeaders) > 0 {
		return r.CustomHeaders
	}
	for _, alias := range []CustomHeaders{r.Headers, r.RequestHeaders, r.HTTPHeaders} {
		if len(alias) > 0 {
			return alias
		}
	}
	return nil
}
