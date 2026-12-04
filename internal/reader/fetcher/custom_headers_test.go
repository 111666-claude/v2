// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fetcher // import "miniflux.app/v2/internal/reader/fetcher"

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"miniflux.app/v2/internal/model"
)

func TestCredentialScopeAllows(t *testing.T) {
	tests := []struct {
		name   string
		anchor string
		dest   string
		want   bool
	}{
		{"same authority different path", "http://127.0.0.1:1111/feed", "http://127.0.0.1:1111/redirect", true},
		{"loopback different ports are different hosts", "http://127.0.0.1:1111/feed", "http://127.0.0.1:2222/target", false},
		{"default port normalization", "http://127.0.0.1/feed", "http://127.0.0.1:80/other", true},
		{"single label host different ports", "http://localhost:1111/", "http://localhost:2222/", false},
		{"subdomain of same registrable domain", "https://feeds.example.org/rss", "https://www.example.org/article", true},
		{"different registrable domain", "https://feeds.example.org/rss", "https://example.net/article", false},
		{"two local domain names", "http://origin.test/feed.xml", "http://target.test/feed.xml", false},
		{"scheme upgrade keeps scope", "http://example.com/", "https://example.com/", true},
		{"explicit default http port", "http://example.com/", "http://example.com:80/", true},
		{"ip and name on same port still different", "http://127.0.0.1:1111/", "http://localhost:1111/", false},
		{"different IP literals", "http://127.0.0.1:1111/", "http://127.0.0.2:1111/", false},
		{"null anchor", "", "http://example.com/", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var anchor, dest *url.URL
			if tt.anchor != "" {
				parsed, err := url.Parse(tt.anchor)
				if err != nil {
					t.Fatalf("bad anchor URL: %v", err)
				}
				anchor = parsed
			}
			parsedDest, err := url.Parse(tt.dest)
			if err != nil {
				t.Fatalf("bad dest URL: %v", err)
			}
			dest = parsedDest

			if got := credentialScopeAllows(anchor, dest); got != tt.want {
				t.Errorf("credentialScopeAllows(%q, %q) = %v, want %v", tt.anchor, tt.dest, got, tt.want)
			}
		})
	}
}

func TestRequestBuilder_CustomHeadersSentToOrigin(t *testing.T) {
	configureFetcherAllowPrivateNetworksOption(t, "1")

	var gotToken string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("X-Service-Token")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	builder := NewRequestBuilder().WithCustomHeaders(
		model.CustomHeaders{{Name: "X-Service-Token", Value: "tok-origin"}},
		server.URL+"/feed",
	)

	resp, err := builder.ExecuteRequest(server.URL + "/feed")
	if err != nil {
		t.Fatalf("ExecuteRequest error: %v", err)
	}
	defer resp.Body.Close()

	if gotToken != "tok-origin" {
		t.Errorf("Origin expected X-Service-Token %q, got %q", "tok-origin", gotToken)
	}
}

// TestRequestBuilder_CustomHeadersNotForwardedToOtherLocalHost reproduces the
// acceptance scenario with two real local HTTP servers on different ports:
// the origin receives the configured header, its cross-host redirect target
// must not.
func TestRequestBuilder_CustomHeadersNotForwardedToOtherLocalHost(t *testing.T) {
	configureFetcherAllowPrivateNetworksOption(t, "1")

	var mu sync.Mutex
	var originToken, targetToken string
	originHits, targetHits := 0, 0

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targetHits++
		targetToken = r.Header.Get("X-Service-Token")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		originHits++
		originToken = r.Header.Get("X-Service-Token")
		mu.Unlock()
		http.Redirect(w, r, target.URL+"/feed.xml", http.StatusFound)
	}))
	defer origin.Close()

	builder := NewRequestBuilder().WithCustomHeaders(
		model.CustomHeaders{{Name: "X-Service-Token", Value: "tok-v1"}},
		origin.URL+"/feed.xml",
	)

	resp, err := builder.ExecuteRequest(origin.URL + "/feed.xml")
	if err != nil {
		t.Fatalf("ExecuteRequest error: %v", err)
	}
	resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()

	if originHits != 1 {
		t.Errorf("Expected the origin to be hit once, got %d", originHits)
	}
	if targetHits != 1 {
		t.Errorf("Expected the redirect target to be hit once, got %d", targetHits)
	}
	if originToken != "tok-v1" {
		t.Errorf("Origin expected the custom header value, got %q", originToken)
	}
	if targetToken != "" {
		t.Errorf("Cross-host redirect target must not receive X-Service-Token, got %q", targetToken)
	}
}

// TestRequestBuilder_CustomHeadersStrippedOnCrossDomainRedirect exercises the
// registrable-domain boundary with hostnames simulated through a proxy.
func TestRequestBuilder_CustomHeadersStrippedOnCrossDomainRedirect(t *testing.T) {
	configureFetcherAllowPrivateNetworksOption(t, "1")

	type receivedRequest struct {
		host  string
		token string
	}
	received := make(chan receivedRequest, 2)

	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- receivedRequest{host: r.Host, token: r.Header.Get("X-Service-Token")}
		if r.Host == "origin.test" {
			http.Redirect(w, r, "http://target.test/feed.xml", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer proxyServer.Close()

	proxyURL, err := url.Parse(proxyServer.URL)
	if err != nil {
		t.Fatalf("Unable to parse proxy URL: %v", err)
	}

	builder := NewRequestBuilder().
		WithCustomApplicationProxyURL(proxyURL).
		UseCustomApplicationProxyURL(true).
		WithCustomHeaders(
			model.CustomHeaders{{Name: "X-Service-Token", Value: "domain-secret"}},
			"http://origin.test/feed.xml",
		)

	resp, err := builder.ExecuteRequest("http://origin.test/feed.xml")
	if err != nil {
		t.Fatalf("ExecuteRequest error: %v", err)
	}
	resp.Body.Close()

	first := <-received
	second := <-received

	if first.host != "origin.test" || first.token != "domain-secret" {
		t.Errorf("Expected origin.test to receive the header, got host=%q token=%q", first.host, first.token)
	}
	if second.host != "target.test" || second.token != "" {
		t.Errorf("Expected target.test to receive no header, got host=%q token=%q", second.host, second.token)
	}
}

// TestRequestBuilder_CustomHeaderRotationUsesNewValue verifies that a freshly
// built builder (as created by each refresh after an API update) sends the
// new header value.
func TestRequestBuilder_CustomHeaderRotationUsesNewValue(t *testing.T) {
	configureFetcherAllowPrivateNetworksOption(t, "1")

	tokens := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokens <- r.Header.Get("X-Service-Token")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	firstBuilder := NewRequestBuilder().WithCustomHeaders(
		model.CustomHeaders{{Name: "X-Service-Token", Value: "tok-v1"}},
		server.URL,
	)
	resp, err := firstBuilder.ExecuteRequest(server.URL)
	if err != nil {
		t.Fatalf("first request error: %v", err)
	}
	resp.Body.Close()

	secondBuilder := NewRequestBuilder().WithCustomHeaders(
		model.CustomHeaders{{Name: "X-Service-Token", Value: "tok-v2"}},
		server.URL,
	)
	resp, err = secondBuilder.ExecuteRequest(server.URL)
	if err != nil {
		t.Fatalf("second request error: %v", err)
	}
	resp.Body.Close()

	if got := <-tokens; got != "tok-v1" {
		t.Errorf("First fetch expected tok-v1, got %q", got)
	}
	if got := <-tokens; got != "tok-v2" {
		t.Errorf("Updated fetch expected tok-v2, got %q", got)
	}
}

func TestRequestBuilder_CustomHeaderValueRedactedInLogs(t *testing.T) {
	configureFetcherAllowPrivateNetworksOption(t, "1")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Service-Token") != "log-secret-value" {
			t.Errorf("Server did not receive the custom header: %q", r.Header.Get("X-Service-Token"))
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	resp, err := NewRequestBuilder().WithCustomHeaders(
		model.CustomHeaders{{Name: "X-Service-Token", Value: "log-secret-value"}},
		server.URL,
	).ExecuteRequest(server.URL)
	if err != nil {
		t.Fatalf("ExecuteRequest error: %v", err)
	}
	resp.Body.Close()

	logOutput := logs.String()
	if !strings.Contains(logOutput, "Making outgoing request") {
		t.Fatalf("Expected the outgoing request to be logged, got:\n%s", logOutput)
	}
	if strings.Contains(logOutput, "log-secret-value") {
		t.Errorf("Debug logs must not contain the custom header value:\n%s", logOutput)
	}
	if !strings.Contains(logOutput, model.RedactedHeaderValue) {
		t.Errorf("Debug logs should show the redacted placeholder:\n%s", logOutput)
	}
}

func TestRequestBuilder_CustomHeadersCloneIsIndependent(t *testing.T) {
	original := NewRequestBuilder().WithCustomHeaders(
		model.CustomHeaders{{Name: "X-Service-Token", Value: "one"}},
		"http://origin.example/feed",
	)
	clone := original.Clone()
	clone.WithCustomHeaders(
		model.CustomHeaders{{Name: "X-Service-Token", Value: "two"}},
		"http://origin.example/feed",
	)

	if got := original.customHeaders.Get("X-Service-Token"); got != "one" {
		t.Errorf("Clone mutation affected the original builder: got %q", got)
	}
	if got := clone.customHeaders.Get("X-Service-Token"); got != "two" {
		t.Errorf("Clone should keep its own headers, got %q", got)
	}
}
