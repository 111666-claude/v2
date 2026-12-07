// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package worker // import "miniflux.app/v2/internal/worker"

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"miniflux.app/v2/internal/hostbackoff"
	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// frozenClock is a manually advanced clock shared by the backoff tracker and
// the two fake hosts, so the whole ordering scenario is deterministic.
type frozenClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *frozenClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *frozenClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// hostRequest is one request observed by a fake host, in server-receipt order.
type hostRequest struct {
	order  int
	label  string
	path   string
	status int
	at     time.Time
}

// requestRecorder is the shared, race-safe view of what the two hosts saw and
// which jobs reached the (fake) refresh processor.
type requestRecorder struct {
	mu        sync.Mutex
	nextOrder int
	events    []hostRequest
	processed map[int64]bool
}

func newRequestRecorder() *requestRecorder {
	return &requestRecorder{processed: make(map[int64]bool)}
}

func (r *requestRecorder) record(label, path string, status int, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextOrder++
	r.events = append(r.events, hostRequest{
		order:  r.nextOrder,
		label:  label,
		path:   path,
		status: status,
		at:     at,
	})
}

func (r *requestRecorder) markProcessed(feedID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.processed[feedID] = true
}

func (r *requestRecorder) snapshot() []hostRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]hostRequest, len(r.events))
	copy(out, r.events)
	return out
}

func (r *requestRecorder) wasProcessed(feedID int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.processed[feedID]
}

func (r *requestRecorder) countLabel(label string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, e := range r.events {
		if e.label == label {
			n++
		}
	}
	return n
}

// TestHostBackoffOrderingTwoHostsFrozenClock verifies the host-level backoff
// contract end to end with real concurrent worker goroutines, two loopback
// HTTP hosts (distinct origins), and a frozen clock:
//
//   - Round 1 at T0: four subscriptions of host A and four of host B are
//     refreshed by 8 concurrent workers. A answers 429 + Retry-After: 60s,
//     arming the shared A backoff until T0+60; B answers 200.
//   - Round 2 at T0+30: new subscriptions of A and B are dispatched. The A
//     jobs are skipped by the worker gate (no request reaches A, the refresh
//     processor is not even called), while both B jobs are fetched.
//   - Round 3 at T0+61: the A backoff has expired. A now answers 200, the
//     success releases the backoff, and A is fetched again.
//   - Round 4 at T0+61: another A subscription is fetched normally, proving
//     the host stays released.
//
// The scenario is run once with Retry-After as delta-seconds and once as an
// HTTP-date, exercising both legal forms required by the parser.
func TestHostBackoffOrderingTwoHostsFrozenClock(t *testing.T) {
	for _, mode := range []string{"seconds", "http-date"} {
		t.Run(mode, func(t *testing.T) {
			runTwoHostOrderingScenario(t, mode)
		})
	}
}

func runTwoHostOrderingScenario(t *testing.T, retryAfterMode string) {
	t.Helper()

	base := time.Date(2026, time.December, 8, 12, 0, 0, 0, time.UTC)
	clock := &frozenClock{now: base}
	backoffDelay := 60 * time.Second
	backoffDeadline := base.Add(backoffDelay)

	tracker := hostbackoff.NewTracker(
		hostbackoff.WithClock(clock.Now),
		hostbackoff.WithMaxDelay(10*time.Minute),
	)
	recorder := newRequestRecorder()

	rssBody := `<?xml version="1.0" encoding="UTF-8"?>` +
		`<rss version="2.0"><channel><title>Example Feed</title>` +
		`<link>http://example.test/</link><description>test</description>` +
		`</channel></rss>`

	// Host A: rate limits until the frozen backoff deadline, then serves 200.
	serverA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if clock.Now().Before(backoffDeadline) {
			retryAfter := "60"
			if retryAfterMode == "http-date" {
				retryAfter = backoffDeadline.Format(time.RFC1123)
			}
			w.Header().Set("Retry-After", retryAfter)
			w.WriteHeader(http.StatusTooManyRequests)
			recorder.record("A", r.URL.Path, http.StatusTooManyRequests, clock.Now())
			_, _ = io.WriteString(w, "rate limited")
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		w.WriteHeader(http.StatusOK)
		recorder.record("A", r.URL.Path, http.StatusOK, clock.Now())
		_, _ = io.WriteString(w, rssBody)
	}))
	defer serverA.Close()

	// Host B: a healthy host that never rate limits.
	serverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		w.WriteHeader(http.StatusOK)
		recorder.record("B", r.URL.Path, http.StatusOK, clock.Now())
		_, _ = io.WriteString(w, rssBody)
	}))
	defer serverB.Close()

	hostA := hostbackoff.Key(serverA.URL)
	hostB := hostbackoff.Key(serverB.URL)
	if hostA == hostB {
		t.Fatalf("the two test servers must map to distinct host keys, both %q", hostA)
	}

	// Direct transport: never route loopback test traffic through the
	// ambient proxy environment.
	directClient := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
		},
	}

	// feedID -> URL. A feeds are 1..8, B feeds are 11..18.
	urlByID := make(map[int64]string)
	for id := int64(1); id <= 8; id++ {
		path := "/a" + string(rune('0'+id)) + ".xml" // ids 1..8 -> /a1.xml .. /a8.xml
		urlByID[id] = serverA.URL + path
	}
	for id := int64(11); id <= 18; id++ {
		path := "/b" + string(rune('0'+(id-10))) + ".xml" // 11 -> /b1.xml .. 18 -> /b8.xml
		urlByID[id] = serverB.URL + path
	}

	// The test processor performs the real HTTP fetch and applies the same
	// tracker policy the production RefreshFeed path uses. It stands in for
	// the database-backed handler so the scheduling behavior is tested
	// hermetically.
	refresh := func(_ *storage.Storage, _ int64, feedID int64, _ bool, shared *hostbackoff.Tracker) *locale.LocalizedErrorWrapper {
		recorder.markProcessed(feedID)

		req, err := http.NewRequest(http.MethodGet, urlByID[feedID], nil)
		if err != nil {
			t.Errorf("build request for feed %d: %v", feedID, err)
			return nil
		}

		resp, err := directClient.Do(req)
		if err != nil {
			t.Errorf("fetch feed %d (%s): %v", feedID, urlByID[feedID], err)
			return nil
		}
		defer resp.Body.Close()

		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Errorf("drain response body for feed %d: %v", feedID, err)
		}

		shared.ObserveResponse(urlByID[feedID], resp.StatusCode, resp.Header.Get("Retry-After"))
		return nil
	}

	w := &worker{id: 42, backoff: tracker, refresh: refresh}

	const concurrentWorkers = 8
	runRound := func(ids ...int64) {
		jobs := make([]model.Job, 0, len(ids))
		for _, id := range ids {
			jobs = append(jobs, model.Job{UserID: 1, FeedID: id, FeedURL: urlByID[id]})
		}

		queue := make(chan model.Job, len(jobs))
		var wg sync.WaitGroup
		for range concurrentWorkers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for job := range queue {
					_, _ = w.handleJob(job)
				}
			}()
		}
		for _, job := range jobs {
			queue <- job
		}
		close(queue)
		wg.Wait() // every job is fully handled (skipped or refreshed) before the round returns
	}

	// Round 1 (T0): four subscriptions per host, all concurrent.
	round1A := []int64{1, 2, 3, 4}
	round1B := []int64{11, 12, 13, 14}
	runRound(append(append([]int64{}, round1A...), round1B...)...)

	if got := recorder.countLabel("A"); got != 4 {
		t.Fatalf("round 1: host A received %d requests, want 4", got)
	}
	if got := recorder.countLabel("B"); got != 4 {
		t.Fatalf("round 1: host B received %d requests, want 4", got)
	}
	for _, e := range recorder.snapshot() {
		if e.label == "A" {
			if e.status != http.StatusTooManyRequests {
				t.Fatalf("round 1: A %s status = %d, want 429", e.path, e.status)
			}
			if !e.at.Equal(base) {
				t.Fatalf("round 1: A %s observed at %v, want frozen %v", e.path, e.at, base)
			}
		}
	}
	if !tracker.IsBlocked(hostA) {
		t.Fatal("round 1: host A must be in backoff after the 429")
	}
	if remaining := tracker.Remaining(hostA); remaining != backoffDelay {
		t.Fatalf("round 1: A remaining backoff = %v, want %v", remaining, backoffDelay)
	}
	if tracker.IsBlocked(hostB) {
		t.Fatal("round 1: healthy host B must not be blocked")
	}
	for _, id := range append(append([]int64{}, round1A...), round1B...) {
		if !recorder.wasProcessed(id) {
			t.Fatalf("round 1: feed %d never reached a worker refresh", id)
		}
	}

	// Round 2 (T0+30s): inside the A backoff window; new subscriptions of
	// both hosts are due.
	clock.Advance(30 * time.Second)
	runRound(5, 6, 15, 16)

	if got := recorder.countLabel("A"); got != 4 {
		t.Fatalf("round 2: host A received %d requests, want still 4 (blocked jobs must be skipped)", got)
	}
	if got := recorder.countLabel("B"); got != 6 {
		t.Fatalf("round 2: host B received %d requests, want 6 (B1..B6)", got)
	}
	for _, id := range []int64{15, 16} {
		if !recorder.wasProcessed(id) {
			t.Fatalf("round 2: host B feed %d should be refreshed", id)
		}
	}
	for _, id := range []int64{5, 6} {
		if recorder.wasProcessed(id) {
			t.Fatalf("round 2: host A feed %d must be skipped by the backoff gate, but the refresh processor ran", id)
		}
	}
	if remaining := tracker.Remaining(hostA); remaining != 30*time.Second {
		t.Fatalf("round 2: A remaining backoff = %v, want 30s", remaining)
	}
	for _, e := range recorder.snapshot() {
		if e.at.Equal(base.Add(30*time.Second)) && e.label != "B" {
			t.Fatalf("round 2: request to blocked host A reached the network: %+v", e)
		}
	}

	// Round 3 (T0+61s): backoff expired; A recovered and serves 200.
	clock.Advance(31 * time.Second)
	runRound(7, 17)

	if got := recorder.countLabel("A"); got != 5 {
		t.Fatalf("round 3: host A received %d requests, want 5 (A7 after expiry)", got)
	}
	if got := recorder.countLabel("B"); got != 7 {
		t.Fatalf("round 3: host B received %d requests, want 7", got)
	}
	assertRequestOutcome(t, recorder, "/a7.xml", "A", http.StatusOK, base.Add(61*time.Second))
	if !recorder.wasProcessed(7) || !recorder.wasProcessed(17) {
		t.Fatal("round 3: both A7 and B7 should be refreshed")
	}
	if tracker.IsBlocked(hostA) {
		t.Fatal("round 3: successful A7 response must release the host backoff")
	}

	// Round 4 (same frozen instant): A stays released and its next
	// subscription is fetched as usual.
	runRound(8, 18)
	if got := recorder.countLabel("A"); got != 6 {
		t.Fatalf("round 4: host A received %d requests, want 6", got)
	}
	if got := recorder.countLabel("B"); got != 8 {
		t.Fatalf("round 4: host B received %d requests, want 8", got)
	}
	assertRequestOutcome(t, recorder, "/a8.xml", "A", http.StatusOK, base.Add(61*time.Second))
	assertRequestOutcome(t, recorder, "/b8.xml", "B", http.StatusOK, base.Add(61*time.Second))
	if tracker.IsBlocked(hostA) || tracker.IsBlocked(hostB) {
		t.Fatal("round 4: neither host should be blocked after successful fetches")
	}

	// Ordering audit: rounds are barrier-separated, so server-receipt
	// order must be non-decreasing in round groups [T0, T0+30, T0+61].
	// The logged sequence is the actual concurrent request order observed
	// by the two hosts (within a round the interleaving is intentionally
	// left nondeterministic).
	events := recorder.snapshot()
	var order strings.Builder
	groupOf := func(at time.Time) int {
		switch {
		case at.Equal(base):
			return 1
		case at.Equal(base.Add(30 * time.Second)):
			return 2
		case at.Equal(base.Add(61 * time.Second)):
			return 3
		default:
			return -1
		}
	}
	prevGroup := 0
	for _, e := range events {
		g := groupOf(e.at)
		if g < 0 {
			t.Fatalf("request %s at unexpected frozen time %v", e.path, e.at)
		}
		if g < prevGroup {
			t.Fatalf("request order crossed round barrier: %s (group %d) after group %d", e.path, g, prevGroup)
		}
		prevGroup = g
		order.WriteString(e.label)
		order.WriteString(e.path)
		order.WriteByte('(')
		order.WriteString(http.StatusText(e.status))
		order.WriteString(") ")
	}
	t.Logf("mode=%s observed server-side request order:\n%s", retryAfterMode, strings.TrimSpace(order.String()))

	// The blocked window must contain exactly the two B requests and no A
	// request, regardless of worker scheduling.
	blockedWindow := base.Add(30 * time.Second)
	blockedPaths := make(map[string]int)
	for _, e := range events {
		if e.at.Equal(blockedWindow) {
			blockedPaths[e.label+e.path]++
		}
	}
	if len(blockedPaths) != 2 || blockedPaths["B/b5.xml"] != 1 || blockedPaths["B/b6.xml"] != 1 {
		t.Fatalf("blocked-window requests = %v, want exactly B/b5.xml and B/b6.xml", blockedPaths)
	}
}

func assertRequestOutcome(t *testing.T, recorder *requestRecorder, path, label string, wantStatus int, wantAt time.Time) {
	t.Helper()
	found := false
	for _, e := range recorder.snapshot() {
		if e.path == path && e.label == label {
			found = true
			if e.status != wantStatus {
				t.Fatalf("%s: status = %d, want %d", path, e.status, wantStatus)
			}
			if !e.at.Equal(wantAt) {
				t.Fatalf("%s: observed at %v, want %v", path, e.at, wantAt)
			}
		}
	}
	if !found {
		t.Fatalf("expected request %s (%s) was never received by the host", path, label)
	}
}

// TestPoolSharesInjectedTracker verifies the pool constructor wires the same
// tracker instance to the pool (and therefore to every worker).
func TestPoolSharesInjectedTracker(t *testing.T) {
	tracker := hostbackoff.NewTracker()
	pool := NewPoolWithTracker(nil, 3, tracker)
	if pool.Backoff() != tracker {
		t.Fatal("NewPoolWithTracker did not retain the injected tracker")
	}
	pool.Shutdown()

	defaultPool := NewPool(nil, 1)
	if defaultPool.Backoff() == nil {
		t.Fatal("NewPool should create a default tracker")
	}
	defaultPool.Shutdown()

	var nilPool *Pool
	if nilPool.Backoff() != nil {
		t.Fatal("Backoff on a nil pool should return nil")
	}
}
