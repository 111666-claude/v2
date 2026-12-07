// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package hostbackoff // import "miniflux.app/v2/internal/hostbackoff"

import (
	"net/http"
	"sync"
	"testing"
	"time"
)

// fakeClock is a manually controlled clock for deterministic tests.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestParseRetryAfter(t *testing.T) {
	base := time.Date(2026, time.December, 8, 12, 0, 0, 0, time.UTC)

	testCases := []struct {
		name      string
		value     string
		now       time.Time
		wantDelay time.Duration
		wantOK    bool
	}{
		{name: "empty", value: "", now: base, wantDelay: 0, wantOK: false},
		{name: "seconds", value: "42", now: base, wantDelay: 42 * time.Second, wantOK: true},
		{name: "seconds with whitespace", value: "  60 ", now: base, wantDelay: 60 * time.Second, wantOK: true},
		{name: "zero seconds", value: "0", now: base, wantDelay: 0, wantOK: true},
		{name: "negative seconds rejected", value: "-5", now: base, wantDelay: 0, wantOK: false},
		{name: "garbage", value: "not-a-retry-after", now: base, wantDelay: 0, wantOK: false},
		{name: "http date future", value: base.Add(60 * time.Second).Format(time.RFC1123), now: base, wantDelay: 60 * time.Second, wantOK: true},
		{name: "http date past", value: base.Add(-30 * time.Second).Format(time.RFC1123), now: base, wantDelay: -30 * time.Second, wantOK: true},
		{name: "http date missing zone", value: "Tue, 21 Oct 2015 07:28:00", now: base, wantDelay: 0, wantOK: false},
		{name: "overflowing seconds", value: "99999999999999999999", now: base, wantDelay: time.Duration(1<<63 - 1), wantOK: true},
		{name: "max int64 seconds", value: "9223372036854775807", now: base, wantDelay: time.Duration(1<<63 - 1), wantOK: true},
		{name: "far future http date", value: time.Date(9999, time.December, 31, 23, 59, 59, 0, time.UTC).Format(time.RFC1123), now: base, wantOK: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseRetryAfter(tc.value, tc.now)
			if ok != tc.wantOK {
				t.Fatalf("ParseRetryAfter(%q) ok = %v, want %v (delay=%v)", tc.value, ok, tc.wantOK, got)
			}
			if tc.name == "far future http date" {
				// The exact overflow-clamped value is implementation defined;
				// it must be a huge positive duration the tracker can cap.
				if got <= 0 {
					t.Fatalf("far future date produced non-positive delay %v", got)
				}
				return
			}
			if got != tc.wantDelay {
				t.Fatalf("ParseRetryAfter(%q) delay = %v, want %v", tc.value, got, tc.wantDelay)
			}
		})
	}
}

func TestTrackerArmClampsAndExpiresWithFrozenClock(t *testing.T) {
	base := time.Date(2026, time.December, 8, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)
	tracker := NewTracker(WithClock(clock.Now), WithMaxDelay(5*time.Minute))

	// An enormous delay is clamped to the configured maximum.
	until := tracker.Arm("host-a.example", 2*time.Hour)
	if want := base.Add(5 * time.Minute); !until.Equal(want) {
		t.Fatalf("Arm returned until=%v, want %v", until, want)
	}
	if !tracker.IsBlocked("host-a.example") {
		t.Fatal("host should be blocked immediately after Arm")
	}
	if remaining := tracker.Remaining("host-a.example"); remaining != 5*time.Minute {
		t.Fatalf("Remaining = %v, want 5m", remaining)
	}

	// Other hosts are unaffected.
	if tracker.IsBlocked("host-b.example") {
		t.Fatal("unrelated host must not be blocked")
	}

	clock.Advance(4 * time.Minute)
	if remaining := tracker.Remaining("host-a.example"); remaining != time.Minute {
		t.Fatalf("Remaining after 4m = %v, want 1m", remaining)
	}
	if !tracker.IsBlocked("host-a.example") {
		t.Fatal("host should still be blocked at +4m")
	}

	clock.Advance(time.Minute + time.Second)
	if tracker.IsBlocked("host-a.example") {
		t.Fatal("host should have expired after the backoff window")
	}
	if _, ok := tracker.Until("host-a.example"); ok {
		t.Fatal("expired entry should be purged on IsBlocked")
	}
}

func TestTrackerArmRetryAfter(t *testing.T) {
	base := time.Date(2026, time.December, 8, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)
	tracker := NewTracker(WithClock(clock.Now), WithMaxDelay(10*time.Minute))

	t.Run("valid seconds", func(t *testing.T) {
		until, applied, valid := tracker.ArmRetryAfter("127.0.0.1:8080", "60")
		if !valid || applied != 60*time.Second {
			t.Fatalf("got valid=%v applied=%v", valid, applied)
		}
		if want := base.Add(60 * time.Second); !until.Equal(want) {
			t.Fatalf("until=%v want %v", until, want)
		}
		if !tracker.IsBlocked("127.0.0.1:8080") {
			t.Fatal("host should be blocked")
		}
	})

	t.Run("http date", func(t *testing.T) {
		dateValue := base.Add(90 * time.Second).Format(time.RFC1123)
		until, applied, valid := tracker.ArmRetryAfter("host-c.example", dateValue)
		if !valid || applied != 90*time.Second {
			t.Fatalf("got valid=%v applied=%v", valid, applied)
		}
		if want := base.Add(90 * time.Second); !until.Equal(want) {
			t.Fatalf("until=%v want %v", until, want)
		}
	})

	t.Run("overly long header is capped", func(t *testing.T) {
		_, applied, valid := tracker.ArmRetryAfter("host-d.example", "99999999999999999999")
		if !valid {
			t.Fatal("overflowing numeric header should still be recognized as a valid number")
		}
		if applied != 10*time.Minute {
			t.Fatalf("applied delay = %v, want cap 10m", applied)
		}
		if remaining := tracker.Remaining("host-d.example"); remaining != 10*time.Minute {
			t.Fatalf("remaining = %v, want 10m", remaining)
		}
	})

	t.Run("malformed header does not block", func(t *testing.T) {
		until, applied, valid := tracker.ArmRetryAfter("host-e.example", "soon please")
		if valid || applied != 0 || !until.IsZero() {
			t.Fatalf("unexpected arm result: valid=%v applied=%v until=%v", valid, applied, until)
		}
		if tracker.IsBlocked("host-e.example") {
			t.Fatal("malformed Retry-After must not arm a backoff")
		}
	})

	t.Run("past date releases", func(t *testing.T) {
		tracker.Arm("host-f.example", time.Hour)
		past := base.Add(-time.Minute).Format(time.RFC1123)
		_, _, valid := tracker.ArmRetryAfter("host-f.example", past)
		if !valid {
			t.Fatal("past HTTP-date is syntactically valid")
		}
		if tracker.IsBlocked("host-f.example") {
			t.Fatal("Retry-After date in the past must release the host")
		}
	})
}

func TestTrackerReleaseAndObserveResponse(t *testing.T) {
	clock := newFakeClock(time.Date(2026, time.December, 8, 12, 0, 0, 0, time.UTC))
	tracker := NewTracker(WithClock(clock.Now))

	feedURL := "http://host-a.example/feed.xml"
	host := Key(feedURL)
	if host != "host-a.example" {
		t.Fatalf("Key = %q", host)
	}

	// 429 with seconds arms the host.
	tracker.ObserveResponse(feedURL, http.StatusTooManyRequests, "30")
	if !tracker.IsBlocked(host) {
		t.Fatal("429 + Retry-After should arm the host")
	}

	// A 5xx response must not release an existing backoff.
	tracker.ObserveResponse(feedURL, 503, "")
	if !tracker.IsBlocked(host) {
		t.Fatal("503 must not release host backoff")
	}

	// A successful 200 releases immediately.
	tracker.ObserveResponse(feedURL, 200, "")
	if tracker.IsBlocked(host) {
		t.Fatal("200 should release the host backoff")
	}

	// A 304 also counts as success and releases.
	tracker.ObserveResponse(feedURL, http.StatusTooManyRequests, "30")
	if !tracker.IsBlocked(host) {
		t.Fatal("re-arm expected")
	}
	tracker.ObserveResponse(feedURL, 304, "")
	if tracker.IsBlocked(host) {
		t.Fatal("304 should release the host backoff")
	}

	// Distinct origins (different ports) are distinct keys.
	if Key("http://127.0.0.1:1000/") == Key("http://127.0.0.1:2000/") {
		t.Fatal("host keys must include the port")
	}
}

func TestTrackerConcurrentAccess(t *testing.T) {
	tracker := NewTracker()

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			host := "host.example"
			tracker.ArmRetryAfter(host, "1")
			_ = tracker.IsBlocked(host)
			_ = tracker.Remaining(host)
			_ = tracker.Snapshot()
			if i%2 == 0 {
				tracker.Release(host)
			} else {
				tracker.ObserveResponse("http://host.example/feed", 429, "2")
			}
		}(i)
	}
	wg.Wait()

	// The tracker must remain usable after the concurrent storm.
	tracker.Release("host.example")
	if tracker.IsBlocked("host.example") {
		t.Fatal("Release did not clear the host")
	}
}
