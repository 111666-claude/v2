// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"miniflux.app/v2/internal/mediaproxy"
)

// TestMediaProxyHonorsSignedIPAddressFamily proves the family encoded in the
// signed proxy URL is enforced when fetching the remote resource. An IPv6-only
// request for an IPv4-only host must fail with a diagnostic 502 rather than
// silently falling back to IPv4.
func TestMediaProxyHonorsSignedIPAddressFamily(t *testing.T) {
	for _, variable := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(variable, "")
	}

	configureTestOptions(t, map[string]string{
		"MEDIA_PROXY_PRIVATE_KEY":        "family-proxy-key",
		"FETCHER_ALLOW_PRIVATE_NETWORKS": "1",
	})

	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstreamServer.Close)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /proxy/{encodedDigest}/{encodedURL}", (&handler{}).mediaProxy)

	t.Run("automatic legacy URL still succeeds", func(t *testing.T) {
		proxyPath := mediaproxy.ProxifyRelativeURL(upstreamServer.URL + "/image.png")
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, proxyPath, nil))

		if recorder.Code != http.StatusOK {
			t.Fatalf("expected automatic mode to succeed, got %d: %s", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("unavailable family returns a diagnostic gateway error", func(t *testing.T) {
		// The test server only listens on IPv4; an IPv6-only selection has no
		// reachable address and must not fall back.
		proxyPath := mediaproxy.ProxifyRelativeURLWithIPAddressFamily(upstreamServer.URL+"/image.png", "ipv6")
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, proxyPath, nil))

		if recorder.Code != http.StatusBadGateway {
			t.Fatalf("expected %d for an unavailable family, got %d", http.StatusBadGateway, recorder.Code)
		}
	})

	t.Run("tampered family digest is rejected", func(t *testing.T) {
		proxyPath := mediaproxy.ProxifyRelativeURLWithIPAddressFamily(upstreamServer.URL+"/image.png", "ipv4")

		// Corrupt the digest segment while keeping the path well-formed.
		pathStart := len("/proxy/")
		rest := proxyPath[pathStart:]
		slash := 0
		for i, c := range rest {
			if c == '/' {
				slash = i
				break
			}
		}
		tampered := proxyPath[:pathStart] + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=" + rest[slash:]

		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, tampered, nil))

		if recorder.Code != http.StatusForbidden {
			t.Fatalf("expected a forged digest to be forbidden, got %d", recorder.Code)
		}
	})
}
