// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package hostbackoff implements a bounded, concurrency-safe per-host backoff
// registry shared by the background fetch workers.
//
// When a host answers with HTTP 429 and a Retry-After header, the host is
// put into backoff until the advertised delay elapses (clamped to a maximum).
// While a host is blocked, jobs for its subscriptions are skipped without
// issuing any HTTP request, while jobs for every other host keep running.
// A successful response releases the backoff. Malformed headers and
// absurdly large values can never block a host indefinitely because the
// applied delay is always bounded.
package hostbackoff // import "miniflux.app/v2/internal/hostbackoff"

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"miniflux.app/v2/internal/urllib"
)

const (
	// DefaultMaxDelay is the upper bound applied to every Retry-After value.
	// It is deliberately short enough to recover quickly from a stale or
	// misbehaving rate limiter while still spacing out retries of a host
	// that keeps answering 429.
	DefaultMaxDelay = 10 * time.Minute

	// maxParsableSeconds is the largest delta-seconds value that can be
	// converted to a time.Duration without overflow.
	maxParsableSeconds = int64(math.MaxInt64 / int64(time.Second))
)

// Tracker keeps the backoff expiry of each host. All methods are safe for
// concurrent use by multiple workers.
type Tracker struct {
	mu       sync.Mutex
	nowFunc  func() time.Time
	maxDelay time.Duration
	until    map[string]time.Time
}

// Option configures a Tracker.
type Option func(*Tracker)

// NewTracker creates an empty host backoff tracker using the real clock and
// the DefaultMaxDelay cap.
func NewTracker(options ...Option) *Tracker {
	t := &Tracker{
		nowFunc:  time.Now,
		maxDelay: DefaultMaxDelay,
		until:    make(map[string]time.Time),
	}
	for _, option := range options {
		option(t)
	}
	if t.maxDelay <= 0 {
		t.maxDelay = DefaultMaxDelay
	}
	return t
}

// WithClock overrides the clock used to evaluate and schedule backoffs. It is
// mainly useful for deterministic tests with a frozen clock.
func WithClock(nowFunc func() time.Time) Option {
	return func(t *Tracker) {
		if nowFunc != nil {
			t.nowFunc = nowFunc
		}
	}
}

// WithMaxDelay overrides the maximum bounded backoff delay. Non-positive
// values fall back to DefaultMaxDelay.
func WithMaxDelay(maxDelay time.Duration) Option {
	return func(t *Tracker) {
		if maxDelay > 0 {
			t.maxDelay = maxDelay
		}
	}
}

// Key returns the host key used to share backoff state between subscriptions
// of the same origin. It uses the same host component (including port) as the
// per-host batch limit, so "https://example.com/feed" and
// "https://example.com/other" share a key while distinct origins do not.
func Key(feedURL string) string {
	return urllib.Domain(feedURL)
}

// ParseRetryAfter parses a Retry-After header value as defined by RFC 9110:
// either a non-negative number of delta-seconds or an HTTP-date (IMF-fixdate
// in RFC 1123 format). The now parameter is used to turn an HTTP-date into a
// remaining delay.
//
// The returned duration is not clamped; callers (Tracker.Arm) enforce the
// bounded maximum. The boolean reports whether the value was syntactically
// valid. A date in the past yields a non-positive duration. Numeric values
// too large for time.Duration are reported as math.MaxInt64 nanoseconds so
// the caller can clamp them instead of failing the parse.
func ParseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}

	// Delta-seconds: a non-negative integer count of seconds.
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds < 0 {
			return 0, false
		}
		if seconds > maxParsableSeconds {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(seconds) * time.Second, true
	} else if numErr, ok := err.(*strconv.NumError); ok && numErr.Err == strconv.ErrRange {
		// The integer is valid but far beyond any representable duration:
		// treat it as an enormous delay and let Arm clamp it.
		return time.Duration(math.MaxInt64), true
	}

	// HTTP-date: "Sun, 06 Nov 1994 08:49:37 GMT".
	if parsedTime, err := time.Parse(time.RFC1123, value); err == nil {
		seconds := parsedTime.Unix() - now.Unix()
		if seconds > maxParsableSeconds {
			return time.Duration(math.MaxInt64), true
		}
		if seconds < -maxParsableSeconds {
			return time.Duration(math.MinInt64), true
		}
		return time.Duration(seconds) * time.Second, true
	}

	return 0, false
}

// IsBlocked reports whether host is currently inside its backoff window.
// Expired entries are removed lazily so the map cannot grow with stale hosts.
func (t *Tracker) IsBlocked(host string) bool {
	now := t.nowFunc()

	t.mu.Lock()
	defer t.mu.Unlock()

	until, exists := t.until[host]
	if !exists {
		return false
	}
	if !now.Before(until) {
		delete(t.until, host)
		return false
	}
	return true
}

// Remaining returns the time still left before host can be requested again.
// It returns zero when the host is not blocked.
func (t *Tracker) Remaining(host string) time.Duration {
	until, ok := t.Until(host)
	if !ok {
		return 0
	}
	if remaining := until.Sub(t.nowFunc()); remaining > 0 {
		return remaining
	}
	return 0
}

// Until returns the absolute time at which the host backoff expires. A boolean
// of false means the host has no active backoff entry.
func (t *Tracker) Until(host string) (time.Time, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	until, exists := t.until[host]
	if !exists {
		return time.Time{}, false
	}
	return until, true
}

// Arm sets the backoff for host to now+delay. The delay is clamped to the
// tracker's maximum so a header can never impose an unbounded block. A
// non-positive delay releases the host. It returns the effective expiry
// time (the zero time when the host was released).
func (t *Tracker) Arm(host string, delay time.Duration) time.Time {
	if delay <= 0 {
		t.Release(host)
		return time.Time{}
	}
	if delay > t.maxDelay {
		delay = t.maxDelay
	}

	until := t.nowFunc().Add(delay)

	t.mu.Lock()
	t.until[host] = until
	t.mu.Unlock()

	return until
}

// ArmRetryAfter parses a Retry-After header value and arms the host backoff
// with the parsed delay clamped to the maximum. When the header is missing or
// malformed no backoff is armed and valid is false; the caller keeps the
// regular per-feed scheduling behavior.
//
// It returns the effective expiry, the delay actually applied (already
// clamped), and whether the header value parsed successfully.
func (t *Tracker) ArmRetryAfter(host, retryAfter string) (until time.Time, applied time.Duration, valid bool) {
	delay, ok := ParseRetryAfter(retryAfter, t.nowFunc())
	if !ok {
		return time.Time{}, 0, false
	}

	if delay < 0 {
		// The advertised date is already in the past: retry immediately.
		t.Release(host)
		return time.Time{}, 0, true
	}

	applied = delay
	if applied > t.maxDelay {
		applied = t.maxDelay
	}
	until = t.Arm(host, applied)
	return until, applied, true
}

// Release removes any backoff for host. It is called after a successful
// request so the host resumes normal scheduling immediately.
func (t *Tracker) Release(host string) {
	t.mu.Lock()
	delete(t.until, host)
	t.mu.Unlock()
}

// ObserveResponse updates the shared host backoff state from an HTTP response
// observed while refreshing a feed. A 429 arms the backoff from its
// Retry-After header; any successful status (2xx or 3xx, including 304)
// releases the host. Other statuses leave the current state untouched.
//
// This is the single policy entry point used by both the production refresh
// path and tests driving the worker loop against loopback servers.
func (t *Tracker) ObserveResponse(feedURL string, statusCode int, retryAfter string) {
	host := Key(feedURL)

	switch {
	case statusCode == http.StatusTooManyRequests:
		t.ArmRetryAfter(host, retryAfter)
	case statusCode >= 200 && statusCode < 400:
		t.Release(host)
	}
}

// Snapshot returns a copy of the active backoff entries keyed by host.
// Expired entries are purged first. It is intended for diagnostics and tests.
func (t *Tracker) Snapshot() map[string]time.Time {
	now := t.nowFunc()

	t.mu.Lock()
	defer t.mu.Unlock()

	snapshot := make(map[string]time.Time, len(t.until))
	for host, until := range t.until {
		if now.Before(until) {
			snapshot[host] = until
		} else {
			delete(t.until, host)
		}
	}
	return snapshot
}
