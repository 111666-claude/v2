// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sharedfetch

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"miniflux.app/v2/internal/reader/fetcher"
)

func copyResponseBody(dst http.ResponseWriter, src io.Reader) {
	if _, err := io.Copy(dst, src); err != nil {
		panic(err)
	}
}

// TestCacheCoalescesConcurrentRequests verifies that many concurrent callers
// sharing the same request shape result in a single upstream HTTP request,
// while every caller still receives the complete response body.
func TestCacheCoalescesConcurrentRequests(t *testing.T) {
	t.Parallel()

	var requestCount atomic.Int64
	const body = `<?xml version="1.0"?><rss></rss>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		w.Header().Set("Content-Type", "application/rss+xml")
		w.Header().Set("ETag", `"etag-1"`)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)

	cache := NewCache()
	const callers = 25

	var wg sync.WaitGroup
	errors := make(chan error, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			builder := fetcher.NewRequestBuilder()
			handler := cache.Do(server.URL+"/feed.xml", builder)
			defer handler.Close()

			if localizedError := handler.LocalizedError(); localizedError != nil {
				errors <- localizedError.Error()
				return
			}
			got, localizedError := handler.ReadBody(1 << 20)
			if localizedError != nil {
				errors <- localizedError.Error()
				return
			}
			if string(got) != body {
				errors <- fmt.Errorf("unexpected body %q", string(got))
			}
			if handler.ETag() != `"etag-1"` {
				errors <- fmt.Errorf("missing etag header")
			}
		}()
	}
	wg.Wait()
	close(errors)

	for err := range errors {
		t.Fatal(err)
	}

	if count := requestCount.Load(); count != 1 {
		t.Fatalf(`Expected exactly one upstream request, got %d`, count)
	}
}

// TestCacheReusesSnapshotWithinTTL verifies that a sequential second caller
// reuses the materialized snapshot instead of performing another fetch.
func TestCacheReusesSnapshotWithinTTL(t *testing.T) {
	t.Parallel()

	var requestCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		fmt.Fprint(w, "hello")
	}))
	t.Cleanup(server.Close)

	cache := NewCache()
	builder := fetcher.NewRequestBuilder()

	for range 3 {
		handler := cache.Do(server.URL, builder)
		if localizedError := handler.LocalizedError(); localizedError != nil {
			t.Fatal(localizedError.Error())
		}
		if _, localizedError := handler.ReadBody(1 << 20); localizedError != nil {
			t.Fatal(localizedError.Error())
		}
		handler.Close()
	}

	if count := requestCount.Load(); count != 1 {
		t.Fatalf(`Expected a single upstream request for sequential TTL-window calls, got %d`, count)
	}
}

// TestCacheExpiresSnapshot verifies that a snapshot is fetched again once the
// TTL elapses, so scheduled refreshes are not served stale shared data.
func TestCacheExpiresSnapshot(t *testing.T) {
	t.Parallel()

	var requestCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		fmt.Fprint(w, "hello")
	}))
	t.Cleanup(server.Close)

	now := time.Now()
	cache := NewCache()
	cache.now = func() time.Time { return now }
	cache.SetTTLForTest(10 * time.Millisecond)
	builder := fetcher.NewRequestBuilder()

	first := cache.Do(server.URL, builder)
	first.Close()

	// Advance beyond the TTL: the next call must perform a new fetch.
	now = now.Add(20 * time.Millisecond)
	second := cache.Do(server.URL, builder)
	second.Close()

	if count := requestCount.Load(); count != 2 {
		t.Fatalf(`Expected two upstream requests after TTL expiry, got %d`, count)
	}
}

// TestCacheSeparatesDifferentRequestShapes verifies that distinct
// credentials or user agents are never coalesced: the shared fetch must stay
// safe when the feeds only look identical at the URL level.
func TestCacheSeparatesDifferentRequestShapes(t *testing.T) {
	t.Parallel()

	var requestCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		fmt.Fprint(w, "hello")
	}))
	t.Cleanup(server.Close)

	cache := NewCache()

	anonymous := fetcher.NewRequestBuilder()
	authenticated := fetcher.NewRequestBuilder().WithUsernameAndPassword("user", "secret")
	customAgent := fetcher.NewRequestBuilder().WithUserAgent("custom-agent/1.0", "default")

	for _, builder := range []*fetcher.RequestBuilder{anonymous, authenticated, customAgent} {
		handler := cache.Do(server.URL, builder)
		if localizedError := handler.LocalizedError(); localizedError != nil {
			t.Fatal(localizedError.Error())
		}
		handler.Close()
	}

	if count := requestCount.Load(); count != 3 {
		t.Fatalf(`Expected three distinct upstream requests for different request shapes, got %d`, count)
	}
}

// TestCacheIgnoresConditionalHeadersInKey verifies that a feed with no
// conditional headers and a feed with ETag/Last-Modified headers still share
// one fetch, which is what lets a fresh duplicate reuse the original's fetch.
func TestCacheIgnoresConditionalHeadersInKey(t *testing.T) {
	t.Parallel()

	var requestCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		fmt.Fprint(w, "hello")
	}))
	t.Cleanup(server.Close)

	cache := NewCache()

	fresh := fetcher.NewRequestBuilder()
	cached := fetcher.NewRequestBuilder().
		WithETag(`"etag-1"`).
		WithLastModified("Mon, 01 Jan 2024 00:00:00 GMT")

	if FetchKey(server.URL, fresh) != FetchKey(server.URL, cached) {
		t.Fatal("Conditional headers must not be part of the shared fetch key")
	}

	for _, builder := range []*fetcher.RequestBuilder{fresh, cached} {
		handler := cache.Do(server.URL, builder)
		if localizedError := handler.LocalizedError(); localizedError != nil {
			t.Fatal(localizedError.Error())
		}
		handler.Close()
	}

	if count := requestCount.Load(); count != 1 {
		t.Fatalf(`Expected one shared upstream request, got %d`, count)
	}
}

// TestCacheBypassesRotatingProxy verifies that the rotating proxy path skips
// the cache entirely since the upstream route is non-deterministic.
func TestCacheBypassesRotatingProxy(t *testing.T) {
	t.Parallel()

	var requestCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		fmt.Fprint(w, "hello")
	}))
	t.Cleanup(server.Close)

	// A minimal forward proxy pointing at the test origin, so requests with
	// the rotator configured still succeed while exercising the proxy path.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream, err := http.NewRequest(r.Method, server.URL+r.URL.RequestURI(), r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		response, err := http.DefaultClient.Do(upstream)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		for key, values := range response.Header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(response.StatusCode)
		copyResponseBody(w, response.Body)
	}))
	t.Cleanup(proxy.Close)

	rotator, err := newRotator(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}

	cache := NewCache()
	builder := fetcher.NewRequestBuilder().WithProxyRotator(rotator)

	for range 2 {
		handler := cache.Do(server.URL, builder)
		if localizedError := handler.LocalizedError(); localizedError != nil {
			t.Fatal(localizedError.Error())
		}
		handler.Close()
	}

	if count := requestCount.Load(); count != 2 {
		t.Fatalf(`Expected two direct upstream requests with a rotating proxy, got %d`, count)
	}
}

// TestCacheHTTPErrorIsReplayedIndependently verifies that when the upstream
// returns an HTTP error, every caller observes the error through its own
// handler but the cache still only performs a single fetch. This mirrors a
// duplicate feed whose upstream is failing: each feed records its own error
// state instead of the failure leaking into the other feed's data.
func TestCacheHTTPErrorIsReplayedIndependently(t *testing.T) {
	t.Parallel()

	var requestCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		http.Error(w, "upstream failure", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	cache := NewCache()
	builder := fetcher.NewRequestBuilder()

	for range 3 {
		handler := cache.Do(server.URL, builder)
		if localizedError := handler.LocalizedError(); localizedError == nil {
			t.Fatal("Every caller must observe the HTTP error independently")
		}
		handler.Close()
	}

	if count := requestCount.Load(); count != 1 {
		t.Fatalf(`Expected one coalesced fetch even for an error response, got %d`, count)
	}
}

// TestCacheTransportErrorIsNotCached verifies that a genuine transport
// failure (no HTTP response at all) is reported to every caller but not cached
// and replayed, so subsequent callers can retry against the upstream.
func TestCacheTransportErrorIsNotCached(t *testing.T) {
	t.Parallel()

	var requestCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		fmt.Fprint(w, "ok")
	}))
	t.Cleanup(server.Close)

	closedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closedServer.URL
	closedServer.Close()

	cache := NewCache()
	builder := fetcher.NewRequestBuilder()

	for range 2 {
		handler := cache.Do(closedURL, builder)
		// The caller must observe the transport failure on every attempt
		// instead of a cached replay.
		if localizedError := handler.LocalizedError(); localizedError == nil {
			t.Fatal("Expected a transport error for an unreachable server")
		}
		handler.Close()
	}

	// The healthy server's cache entry must remain unaffected by the failed
	// requests, and the failed origin must not have created a cache entry.
	handler := cache.Do(server.URL, builder)
	if localizedError := handler.LocalizedError(); localizedError != nil {
		t.Fatal(localizedError.Error())
	}
	handler.Close()
	if count := requestCount.Load(); count != 1 {
		t.Fatalf(`Expected one fetch for the healthy server, got %d`, count)
	}
}

// TestCacheDoesNotShare304AcrossDifferentConditionalHeaders verifies the key
// safety property of conditional responses: a 304 produced for one feed's
// ETag must not be replayed for a request carrying different conditional
// headers (or none at all), since "not modified" is relative to the
// requester's own representation.
func TestCacheDoesNotShare304AcrossDifferentConditionalHeaders(t *testing.T) {
	t.Parallel()

	var requestCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		if r.Header.Get("If-None-Match") == `"etag-A"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"etag-B"`)
		fmt.Fprint(w, "fresh content")
	}))
	t.Cleanup(server.Close)

	cache := NewCache()

	// First request carries the conditional headers that yield a 304.
	conditional := fetcher.NewRequestBuilder().WithETag(`"etag-A"`)
	first := cache.Do(server.URL, conditional)
	if first.IsModified("", "") {
		t.Fatalf("Expected a not-modified response for the conditional request")
	}
	first.Close()

	// A second request with the same conditional headers coalesces onto the
	// cached 304 without another upstream request.
	identical := cache.Do(server.URL, fetcher.NewRequestBuilder().WithETag(`"etag-A"`))
	if identical.IsModified("", "") {
		t.Fatalf("Identical conditional request should reuse the 304")
	}
	identical.Close()
	if count := requestCount.Load(); count != 1 {
		t.Fatalf("The matching 304 should be reused, expected 1 request, got %d", count)
	}

	// An unconditional request must not inherit that 304: it performs its
	// own fetch and receives the full 200 body.
	unconditional := fetcher.NewRequestBuilder()
	second := cache.Do(server.URL, unconditional)
	if !second.IsModified("", "") {
		t.Fatalf("Unconditional request must not inherit a 304")
	}
	body, localizedError := second.ReadBody(1 << 20)
	if localizedError != nil {
		t.Fatal(localizedError.Error())
	}
	if string(body) != "fresh content" {
		t.Fatalf("Unexpected body %q", string(body))
	}
	second.Close()

	if count := requestCount.Load(); count != 2 {
		t.Fatalf("Expected two upstream requests (304 then 200), got %d", count)
	}

	// Once a full 200 has replaced the 304, any request (including one with
	// different conditional headers) safely shares it, since a complete body
	// does not depend on the requester's ETag.
	otherConditional := cache.Do(server.URL, fetcher.NewRequestBuilder().WithETag(`"etag-Z"`))
	if !otherConditional.IsModified("", "") {
		t.Fatalf("A full 200 snapshot must be shared with differently-conditioned requests")
	}
	otherConditional.Close()

	if count := requestCount.Load(); count != 2 {
		t.Fatalf("The shared 200 should be reused, expected 2 requests, got %d", count)
	}
}

// TestCacheShares200AcrossConditionalAndUnconditionalRequests verifies that a
// full 200 response remains shareable regardless of conditional headers: this
// is the normal case for a fresh duplicate refreshing alongside the original.
func TestCacheShares200AcrossConditionalAndUnconditionalRequests(t *testing.T) {
	t.Parallel()

	var requestCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		w.Header().Set("ETag", `"etag-A"`)
		fmt.Fprint(w, "full body")
	}))
	t.Cleanup(server.Close)

	cache := NewCache()

	first := cache.Do(server.URL, fetcher.NewRequestBuilder().WithETag(`"etag-A"`))
	if !first.IsModified("", "") {
		t.Fatalf("Expected a modified (200) response")
	}
	first.Close()

	second := cache.Do(server.URL, fetcher.NewRequestBuilder())
	if !second.IsModified("", "") {
		t.Fatalf("The 200 must be shared with an unconditional request")
	}
	second.Close()

	if count := requestCount.Load(); count != 1 {
		t.Fatalf("Expected one shared 200 fetch, got %d", count)
	}
}
