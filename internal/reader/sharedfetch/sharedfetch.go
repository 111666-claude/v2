// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package sharedfetch lets several feeds backed by the same upstream URL share
// a single HTTP fetch while keeping every feed's processing, error state and
// counters independent.
//
// A refresh of an explicit feed duplicate would otherwise hit the exact same
// upstream URL as the original feed, potentially within milliseconds. This
// package deduplicates those requests: the first refresh performs the HTTP
// call and materializes the response (status, headers and body) into a
// snapshot, while concurrent and near-concurrent refreshes reuse the snapshot
// instead of opening a second connection. Each caller still receives its own
// [fetcher.ResponseHandler] and decides on its own whether the response is an
// error, a rate-limit or fresh content, so a failure of one feed can never
// pollute another.
package sharedfetch

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"

	"miniflux.app/v2/internal/reader/fetcher"
)

// defaultSnapshotTTL bounds how long a materialized response can be reused.
// The goal is to coalesce the duplicate refreshes produced by a single
// refresh wave (the worker pool and the CLI batch process a batch
// concurrently), not to build a general HTTP cache: a later scheduled
// refresh performs a new fetch and gets its own conditional-request
// handling.
const defaultSnapshotTTL = 30 * time.Second

// SnapshotTTL is the default snapshot lifetime applied to new caches. It is a
// variable rather than a constant so integration tests can shorten it instead
// of sleeping for the full production window.
var SnapshotTTL = defaultSnapshotTTL

// SnapshotTTLForTest exposes the default configured TTL to test packages that
// need to wait for a snapshot to expire.
func SnapshotTTLForTest() time.Duration {
	return SnapshotTTL
}

// Snapshot is a materialized HTTP response that can be replayed for several
// feeds without touching the network again.
type Snapshot struct {
	// StatusCode is the HTTP status code returned by the upstream server.
	StatusCode int
	// Header is a copy of the response headers.
	Header http.Header
	// Body is the fully read response body. It is empty for responses that do
	// not carry a body (for example 304 Not Modified).
	Body []byte
	// EffectiveURL is the final URL after redirects.
	EffectiveURL string
	// ClientErr captures a transport-level failure, mirroring the error
	// argument of fetcher.NewResponseHandler.
	ClientErr error
	// FetchedAt is when the underlying HTTP request completed.
	FetchedAt time.Time
	// conditionalKey records the If-None-Match/If-Modified-Since signature the
	// request carried. It is only meaningful for 304 responses, which can be
	// shared solely with requests sending the same conditional headers.
	conditionalKey string
}

// expired reports whether the snapshot is older than the given TTL and
// therefore too old to be reused.
func (s *Snapshot) expired(now time.Time, ttl time.Duration) bool {
	return now.Sub(s.FetchedAt) > ttl
}

// reusableBy reports whether the snapshot can serve a request with the given
// conditional-header signature. Full responses (including HTTP errors with a
// body) are reusable by any caller; a 304 is only meaningful for a request
// whose conditional headers match the one that produced it.
func (s *Snapshot) reusableBy(conditionalKey string) bool {
	if s == nil || s.ClientErr != nil {
		return false
	}
	if s.StatusCode != http.StatusNotModified {
		return true
	}
	return s.conditionalKey == conditionalKey
}

// newResponseHandler replays the snapshot through a synthetic http.Response,
// giving every caller an independent fetcher.ResponseHandler backed by a
// fresh reader over the shared, immutable body.
func (s *Snapshot) newResponseHandler() *fetcher.ResponseHandler {
	if s.ClientErr != nil {
		return fetcher.NewResponseHandler(nil, s.ClientErr)
	}

	effectiveURL, err := url.Parse(s.EffectiveURL)
	if err != nil {
		// EffectiveURL always comes from a real request URL, so this cannot
		// happen in practice.
		effectiveURL = &url.URL{}
	}

	response := &http.Response{
		Status:     http.StatusText(s.StatusCode),
		StatusCode: s.StatusCode,
		Header:     s.Header.Clone(),
		Request:    &http.Request{URL: effectiveURL},
		Body:       io.NopCloser(bytes.NewReader(s.Body)),
		// ContentLength lets ResponseHandler.LocalizedError detect empty
		// bodies the same way it does for a real response.
		ContentLength: int64(len(s.Body)),
	}
	return fetcher.NewResponseHandler(response, nil)
}

// inFlightCall lets concurrent callers wait for a request another caller is
// already performing.
type inFlightCall struct {
	done chan struct{}
	snap *Snapshot
}

// Cache coalesces identical outgoing feed requests. It is safe for
// concurrent use; a single process-wide instance is shared by all workers.
type Cache struct {
	mu         sync.Mutex
	calls      map[string]*inFlightCall
	entries    map[string]*Snapshot
	keyLocks   map[string]*sync.Mutex
	keyLocksMu sync.Mutex
	now        func() time.Time
	ttl        time.Duration
}

// SetTTLForTest overrides the snapshot lifetime of this cache only, so a test
// that needs snapshots to expire quickly does not change the behavior of
// caches used by other tests running in parallel.
func (c *Cache) SetTTLForTest(ttl time.Duration) {
	c.mu.Lock()
	c.ttl = ttl
	c.mu.Unlock()
}

// NewCache creates an empty shared fetch cache.
func NewCache() *Cache {
	return &Cache{
		calls:    make(map[string]*inFlightCall),
		entries:  make(map[string]*Snapshot),
		keyLocks: make(map[string]*sync.Mutex),
		now:      time.Now,
		ttl:      SnapshotTTL,
	}
}

// FetchKey derives a stable key identifying an upstream request independently
// of the feed's conditional HTTP headers. Duplicate feeds of the same URL
// share a key even when their ETag/Last-Modified values differ, while feeds
// using different credentials, cookies, user agents or proxy settings get
// distinct keys and therefore distinct, safe requests.
func FetchKey(requestURL string, builder *fetcher.RequestBuilder) string {
	h := sha256.New()
	h.Write([]byte(requestURL))
	h.Write([]byte{0})

	// RequestBuilder exposes its configuration through the headers it sends,
	// which covers the user agent, credentials and cookies. Sorting the header
	// names makes the key independent of map iteration order.
	headers := builder.HeadersSnapshot()
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		// Conditional headers are per-feed state; excluding them is what
		// allows a fresh duplicate to reuse the original feed's response.
		canonicalName := http.CanonicalHeaderKey(name)
		if canonicalName == "If-None-Match" || canonicalName == "If-Modified-Since" {
			continue
		}
		h.Write([]byte(name))
		h.Write([]byte{':'})
		h.Write([]byte(headers.Get(name)))
		h.Write([]byte{'\n'})
	}
	h.Write([]byte{0})
	h.Write([]byte(builder.OptionsSnapshot()))

	return hex.EncodeToString(h.Sum(nil))
}

// conditionalHeadersKey returns a stable signature of the request's
// conditional headers, or an empty string for an unconditional request.
func conditionalHeadersKey(builder *fetcher.RequestBuilder) string {
	headers := builder.HeadersSnapshot()
	ifNoneMatch := headers.Get("If-None-Match")
	ifModifiedSince := headers.Get("If-Modified-Since")
	if ifNoneMatch == "" && ifModifiedSince == "" {
		return ""
	}
	return ifNoneMatch + "|" + ifModifiedSince
}

// Do executes requestURL using the given builder, reusing a recent or
// in-flight snapshot when another caller with the same FetchKey already
// performed a compatible request. The returned ResponseHandler is exclusive
// to the caller and must be closed after use.
func (c *Cache) Do(requestURL string, builder *fetcher.RequestBuilder) *fetcher.ResponseHandler {
	// The proxy rotator picks a different proxy per execution, so neither the
	// request path nor the resulting response can safely be shared.
	if builder.UsesRotatingProxy() {
		slog.Debug("Shared feed fetch: bypassing cache because a rotating proxy is configured",
			slog.String("feed_url", requestURL),
		)
		return fetcher.NewResponseHandler(builder.ExecuteRequest(requestURL))
	}

	key := FetchKey(requestURL, builder)
	conditionalKey := conditionalHeadersKey(builder)
	now := c.now()

	// Fast path: a still-fresh, compatible snapshot is available.
	c.mu.Lock()
	snap, ok := c.entries[key]
	if ok && !snap.expired(now, c.ttl) && snap.reusableBy(conditionalKey) {
		c.mu.Unlock()
		slog.Debug("Shared feed fetch: reusing cached response",
			slog.String("feed_url", requestURL),
			slog.Int("body_size", len(snap.Body)),
		)
		return snap.newResponseHandler()
	}

	// Join a compatible in-flight request instead of opening a second
	// connection. An in-flight 304 for different conditional headers is not
	// joined: that caller performs its own request below.
	if call, ok := c.calls[key]; ok {
		c.mu.Unlock()
		return c.joinOrFetch(requestURL, builder, key, conditionalKey, call)
	}

	call := &inFlightCall{done: make(chan struct{})}
	c.calls[key] = call
	c.mu.Unlock()

	newSnap := c.execute(requestURL, builder)
	newSnap.conditionalKey = conditionalKey
	call.snap = newSnap
	close(call.done)

	c.mu.Lock()
	delete(c.calls, key)
	// A transport failure is not cached: it may be transient and the next
	// caller should be able to retry rather than replay the failure.
	if newSnap.ClientErr == nil {
		c.entries[key] = newSnap
	}
	c.mu.Unlock()

	return newSnap.newResponseHandler()
}

// joinOrFetch waits for an in-flight request and reuses its snapshot when it
// is compatible; otherwise it performs the caller's own request.
func (c *Cache) joinOrFetch(requestURL string, builder *fetcher.RequestBuilder, key, conditionalKey string, call *inFlightCall) *fetcher.ResponseHandler {
	slog.Debug("Shared feed fetch: joining in-flight request",
		slog.String("feed_url", requestURL),
	)
	<-call.done

	if call.snap.reusableBy(conditionalKey) {
		return call.snap.newResponseHandler()
	}

	// The joined request answered with a 304 for different conditional
	// headers. Fall back to a dedicated request, serialized per key so a burst
	// of incompatible 304s still does not open one connection per feed.
	slog.Debug("Shared feed fetch: in-flight response not reusable, fetching directly",
		slog.String("feed_url", requestURL),
	)

	unlock := c.lockKey(key)
	defer unlock()

	if snap := c.lookupReusable(key, conditionalKey); snap != nil {
		return snap.newResponseHandler()
	}

	snap := c.execute(requestURL, builder)
	snap.conditionalKey = conditionalKey

	c.mu.Lock()
	if snap.ClientErr == nil {
		c.entries[key] = snap
	}
	c.mu.Unlock()

	return snap.newResponseHandler()
}

// lookupReusable returns a fresh, compatible cached snapshot for the key, or
// nil when none is available.
func (c *Cache) lookupReusable(key, conditionalKey string) *Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()

	snap, ok := c.entries[key]
	if !ok || snap.expired(c.now(), c.ttl) || !snap.reusableBy(conditionalKey) {
		return nil
	}
	return snap
}

// lockKey serializes requests for a single cache key that cannot share a
// response, while keeping different keys fully concurrent.
func (c *Cache) lockKey(key string) func() {
	c.keyLocksMu.Lock()
	lock, ok := c.keyLocks[key]
	if !ok {
		lock = &sync.Mutex{}
		c.keyLocks[key] = lock
	}
	c.keyLocksMu.Unlock()

	lock.Lock()
	return lock.Unlock
}

// execute performs the HTTP request and materializes the response body so it
// can be replayed. The original response body is always closed here.
func (c *Cache) execute(requestURL string, builder *fetcher.RequestBuilder) *Snapshot {
	snap := &Snapshot{FetchedAt: c.now()}

	response, err := builder.ExecuteRequest(requestURL)
	if err != nil {
		snap.ClientErr = err
		return snap
	}
	defer response.Body.Close()

	snap.StatusCode = response.StatusCode
	snap.Header = response.Header.Clone()
	snap.EffectiveURL = response.Request.URL.String()

	// Read everything eagerly: a shared body must be owned by the cache, not
	// by a network connection that a single caller closes. A body read error
	// is surfaced as a transport error to every caller, matching the behavior
	// each of them would have observed on a dedicated request.
	body, readErr := io.ReadAll(response.Body)
	if readErr != nil {
		snap.ClientErr = readErr
		snap.Body = nil
		return snap
	}
	snap.Body = body

	return snap
}
