// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"miniflux.app/v2/internal/crypto"
	"miniflux.app/v2/internal/model"
)

// fakeDeliveryRepo is an in-memory DeliveryRepository used by the fast
// state-machine tests.
type fakeDeliveryRepo struct {
	mu         sync.Mutex
	deliveries map[int64]*model.WebhookDelivery
	nextID     int64
	createErr  error
}

func newFakeDeliveryRepo() *fakeDeliveryRepo {
	return &fakeDeliveryRepo{deliveries: make(map[int64]*model.WebhookDelivery)}
}

func cloneDelivery(d *model.WebhookDelivery) *model.WebhookDelivery {
	copied := *d
	return &copied
}

func (r *fakeDeliveryRepo) CreateWebhookDelivery(delivery *model.WebhookDelivery) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.createErr != nil {
		return r.createErr
	}

	r.nextID++
	delivery.ID = r.nextID
	if delivery.Status == "" {
		delivery.Status = model.WebhookDeliveryStatusPending
	}
	r.deliveries[delivery.ID] = cloneDelivery(delivery)
	return nil
}

func (r *fakeDeliveryRepo) ListDueWebhookDeliveries(limit int) (model.WebhookDeliveries, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	deliveries := make(model.WebhookDeliveries, 0)
	for _, delivery := range r.deliveries {
		if delivery.Status == model.WebhookDeliveryStatusPending && !delivery.NextAttemptAt.After(now) {
			deliveries = append(deliveries, cloneDelivery(delivery))
		}
	}

	sort.Slice(deliveries, func(i, j int) bool { return deliveries[i].ID < deliveries[j].ID })
	if limit > 0 && len(deliveries) > limit {
		deliveries = deliveries[:limit]
	}
	return deliveries, nil
}

func (r *fakeDeliveryRepo) MarkWebhookDeliverySucceeded(id, attempts int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	delivery, ok := r.deliveries[id]
	if !ok {
		return nil
	}
	delivery.Status = model.WebhookDeliveryStatusSucceeded
	delivery.Attempts = int(attempts)
	delivery.LastError = ""
	now := time.Now()
	delivery.DeliveredAt = &now
	delivery.UpdatedAt = now
	return nil
}

func (r *fakeDeliveryRepo) MarkWebhookDeliveryRetry(id, attempts int64, lastError string, nextAttemptAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	delivery, ok := r.deliveries[id]
	if !ok {
		return nil
	}
	delivery.Status = model.WebhookDeliveryStatusPending
	delivery.Attempts = int(attempts)
	delivery.LastError = lastError
	delivery.NextAttemptAt = nextAttemptAt
	delivery.UpdatedAt = time.Now()
	return nil
}

func (r *fakeDeliveryRepo) MarkWebhookDeliveryFailed(id, attempts int64, lastError string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	delivery, ok := r.deliveries[id]
	if !ok {
		return nil
	}
	delivery.Status = model.WebhookDeliveryStatusFailed
	delivery.Attempts = int(attempts)
	delivery.LastError = lastError
	delivery.UpdatedAt = time.Now()
	return nil
}

func (r *fakeDeliveryRepo) Get(id int64) *model.WebhookDelivery {
	r.mu.Lock()
	defer r.mu.Unlock()
	if delivery, ok := r.deliveries[id]; ok {
		return cloneDelivery(delivery)
	}
	return nil
}

func (r *fakeDeliveryRepo) All() model.WebhookDeliveries {
	r.mu.Lock()
	defer r.mu.Unlock()
	deliveries := make(model.WebhookDeliveries, 0, len(r.deliveries))
	for _, delivery := range r.deliveries {
		deliveries = append(deliveries, cloneDelivery(delivery))
	}
	sort.Slice(deliveries, func(i, j int) bool { return deliveries[i].ID < deliveries[j].ID })
	return deliveries
}

// recordedWebhookRequest captures the wire evidence of one receiver call.
type recordedWebhookRequest struct {
	EventID   string
	EventType string
	Signature string
	Body      []byte
}

// webhookFixture is a local HTTP endpoint whose behavior is controlled by
// the test through the respond hook. It records every request so tests can
// assert stable IDs, signatures and duplicate delivery.
type webhookFixture struct {
	t       *testing.T
	server  *httptest.Server
	mu      sync.Mutex
	records []recordedWebhookRequest
	respond func(requestNumber int, rec recordedWebhookRequest, w http.ResponseWriter, r *http.Request)
}

func newWebhookFixture(t *testing.T, respond func(requestNumber int, rec recordedWebhookRequest, w http.ResponseWriter, r *http.Request)) *webhookFixture {
	t.Helper()

	fixture := &webhookFixture{t: t, respond: respond}
	fixture.server = httptest.NewServer(http.HandlerFunc(fixture.handle))
	t.Cleanup(fixture.server.Close)
	return fixture
}

func (f *webhookFixture) handle(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("unable to read webhook request body: %v", err)
	}

	rec := recordedWebhookRequest{
		EventID:   r.Header.Get(EventIDHeader),
		EventType: r.Header.Get("X-Miniflux-Event-Type"),
		Signature: r.Header.Get("X-Miniflux-Signature"),
		Body:      body,
	}

	f.mu.Lock()
	f.records = append(f.records, rec)
	requestNumber := len(f.records)
	f.mu.Unlock()

	if f.respond != nil {
		f.respond(requestNumber, rec, w, r)
		return
	}

	w.WriteHeader(http.StatusOK)
}

func (f *webhookFixture) Snapshot() []recordedWebhookRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedWebhookRequest(nil), f.records...)
}

func (f *webhookFixture) RequestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.records)
}

func (f *webhookFixture) EventIDCounts() map[string]int {
	counts := make(map[string]int)
	for _, rec := range f.Snapshot() {
		counts[rec.EventID]++
	}
	return counts
}

func testWebhookFeedAndEntries() (*model.Feed, model.Entries) {
	feed := &model.Feed{
		ID:       42,
		UserID:   7,
		Title:    "Example Feed",
		FeedURL:  "https://example.org/feed.xml",
		SiteURL:  "https://example.org",
		Category: &model.Category{ID: 3, Title: "News"},
	}
	entries := model.Entries{
		&model.Entry{ID: 101, UserID: 7, FeedID: 42, Title: "First article", URL: "https://example.org/1", Status: "unread"},
		&model.Entry{ID: 102, UserID: 7, FeedID: 42, Title: "Second article", URL: "https://example.org/2", Status: "unread"},
	}
	return feed, entries
}

func fastTestOptions() Options {
	return Options{
		PollInterval:   5 * time.Millisecond,
		BatchSize:      10,
		MaxAttempts:    5,
		InitialBackoff: 2 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
		HTTPTimeout:    150 * time.Millisecond,
	}
}

func waitForFakeStatus(t *testing.T, repo *fakeDeliveryRepo, id int64, want string, timeout time.Duration) *model.WebhookDelivery {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if delivery := repo.Get(id); delivery != nil && delivery.Status == want {
			return delivery
		}
		time.Sleep(2 * time.Millisecond)
	}

	delivery := repo.Get(id)
	t.Fatalf("timed out waiting for delivery %d status %q (last state: %+v)", id, want, delivery)
	return nil
}

// scriptedSender fails the first failTimes calls with the given error and
// succeeds afterwards.
type scriptedSender struct {
	mu        sync.Mutex
	calls     int
	failTimes int
	err       error
}

func (s *scriptedSender) Deliver(_ context.Context, _ *model.WebhookDelivery) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.calls <= s.failTimes {
		return s.err
	}
	return nil
}

func (s *scriptedSender) CallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func TestEnqueueNewEntriesPersistsCompatiblePayload(t *testing.T) {
	repo := newFakeDeliveryRepo()
	feed, entries := testWebhookFeedAndEntries()

	eventID, err := EnqueueNewEntries(repo, feed, entries, "http://webhook.example/hook", "signing-secret")
	if err != nil {
		t.Fatalf("EnqueueNewEntries returned an error: %v", err)
	}
	if eventID == "" {
		t.Fatal("expected a non-empty stable event ID")
	}

	stored := repo.Get(1)
	if stored == nil {
		t.Fatal("delivery record was not persisted")
	}
	if stored.EventID != eventID {
		t.Fatalf("stored event ID %q does not match returned %q", stored.EventID, eventID)
	}
	if stored.Status != model.WebhookDeliveryStatusPending {
		t.Fatalf("expected pending status, got %q", stored.Status)
	}
	if stored.EventType != NewEntriesEventType {
		t.Fatalf("unexpected event type %q", stored.EventType)
	}
	if stored.WebhookURL != "http://webhook.example/hook" || stored.WebhookSecret != "signing-secret" {
		t.Fatal("delivery record did not keep endpoint and secret")
	}

	var event WebhookNewEntriesEvent
	if err := json.Unmarshal([]byte(stored.Payload), &event); err != nil {
		t.Fatalf("persisted payload is not the compatible event JSON: %v", err)
	}
	if event.EventType != NewEntriesEventType {
		t.Fatalf("payload event_type = %q", event.EventType)
	}
	if event.Feed == nil || event.Feed.ID != 42 || event.Feed.Title != "Example Feed" {
		t.Fatalf("payload feed mapping wrong: %+v", event.Feed)
	}
	if len(event.Entries) != 2 || event.Entries[0].ID != 101 || event.Entries[1].ID != 102 {
		t.Fatalf("payload entries mapping wrong: %+v", event.Entries)
	}

	// The persisted body must be byte-identical to the body produced by the
	// direct client path for the same event.
	directBody, err := json.Marshal(NewNewEntriesEvent(feed, entries))
	if err != nil {
		t.Fatal(err)
	}
	if stored.Payload != string(directBody) {
		t.Fatal("persisted payload diverges from the direct event body")
	}
}

func TestDispatcherRetriesTransientFailuresUntilSuccess(t *testing.T) {
	repo := newFakeDeliveryRepo()
	feed, entries := testWebhookFeedAndEntries()
	eventID, err := EnqueueNewEntries(repo, feed, entries, "http://webhook.example/hook", "secret")
	if err != nil {
		t.Fatal(err)
	}

	sender := &scriptedSender{failTimes: 3, err: &HTTPStatusError{StatusCode: http.StatusInternalServerError}}
	dispatcher := NewDispatcherWithSender(repo, sender, fastTestOptions())
	dispatcher.Start()
	defer dispatcher.Shutdown()

	delivery := waitForFakeStatus(t, repo, 1, model.WebhookDeliveryStatusSucceeded, 5*time.Second)
	if delivery.Attempts != 4 {
		t.Fatalf("expected 4 attempts (3 failures + success), got %d", delivery.Attempts)
	}
	if sender.CallCount() != 4 {
		t.Fatalf("expected sender calls = 4, got %d", sender.CallCount())
	}
	if delivery.EventID != eventID {
		t.Fatal("event ID changed during retries")
	}
}

func TestDispatcherPermanentClientErrorFailsImmediately(t *testing.T) {
	repo := newFakeDeliveryRepo()
	feed, entries := testWebhookFeedAndEntries()
	if _, err := EnqueueNewEntries(repo, feed, entries, "http://webhook.example/hook", "secret"); err != nil {
		t.Fatal(err)
	}

	sender := &scriptedSender{failTimes: 100, err: &HTTPStatusError{StatusCode: http.StatusNotFound}}
	opts := fastTestOptions()
	opts.MaxAttempts = 5
	dispatcher := NewDispatcherWithSender(repo, sender, opts)
	dispatcher.Start()
	defer dispatcher.Shutdown()

	delivery := waitForFakeStatus(t, repo, 1, model.WebhookDeliveryStatusFailed, 5*time.Second)
	if delivery.Attempts != 1 {
		t.Fatalf("permanent 404 must not be retried; attempts = %d", delivery.Attempts)
	}
	if sender.CallCount() != 1 {
		t.Fatalf("permanent failure must produce exactly one call, got %d", sender.CallCount())
	}
	if delivery.LastError == "" || !strings.Contains(delivery.LastError, "404") {
		t.Fatalf("expected the last error to mention status 404, got %q", delivery.LastError)
	}
}

func TestDispatcherExhaustsRetryBudgetAndMarksFailed(t *testing.T) {
	repo := newFakeDeliveryRepo()
	feed, entries := testWebhookFeedAndEntries()
	if _, err := EnqueueNewEntries(repo, feed, entries, "http://webhook.example/hook", "secret"); err != nil {
		t.Fatal(err)
	}

	sender := &scriptedSender{failTimes: 100, err: errors.New("connection refused")}
	opts := fastTestOptions()
	opts.MaxAttempts = 3
	dispatcher := NewDispatcherWithSender(repo, sender, opts)
	dispatcher.Start()
	defer dispatcher.Shutdown()

	delivery := waitForFakeStatus(t, repo, 1, model.WebhookDeliveryStatusFailed, 5*time.Second)
	if delivery.Attempts != 3 {
		t.Fatalf("expected exactly MaxAttempts=3 attempts, got %d", delivery.Attempts)
	}
	if sender.CallCount() != 3 {
		t.Fatalf("expected 3 sender calls, got %d", sender.CallCount())
	}
}

func TestFailedRecordDoesNotBlockLaterEventInSameSweep(t *testing.T) {
	repo := newFakeDeliveryRepo()
	feed, entries := testWebhookFeedAndEntries()

	// Record 1 points at a permanently failing endpoint.
	if _, err := EnqueueNewEntries(repo, feed, entries, "http://bad.example/hook", "secret"); err != nil {
		t.Fatal(err)
	}
	// Record 2 points at a healthy endpoint and must be processed in the same sweep.
	if _, err := EnqueueNewEntries(repo, feed, entries, "http://good.example/hook", "secret"); err != nil {
		t.Fatal(err)
	}

	sender := &mixedSender{
		errorsByURL: map[string]error{
			"http://bad.example/hook": &HTTPStatusError{StatusCode: http.StatusForbidden},
		},
	}
	dispatcher := NewDispatcherWithSender(repo, sender, fastTestOptions())
	dispatcher.ProcessOnce(context.Background())

	bad := repo.Get(1)
	good := repo.Get(2)
	if bad == nil || bad.Status != model.WebhookDeliveryStatusFailed {
		t.Fatalf("record 1 should be failed, got %+v", bad)
	}
	if good == nil || good.Status != model.WebhookDeliveryStatusSucceeded {
		t.Fatalf("record 2 should succeed despite record 1 failure, got %+v", good)
	}
}

type mixedSender struct {
	errorsByURL map[string]error
}

func (s *mixedSender) Deliver(_ context.Context, delivery *model.WebhookDelivery) error {
	if err, ok := s.errorsByURL[delivery.WebhookURL]; ok {
		return err
	}
	return nil
}

func TestBackoffDelayIsExponentialAndCapped(t *testing.T) {
	opts := Options{InitialBackoff: 10 * time.Millisecond, MaxBackoff: 100 * time.Millisecond}.Normalized()

	got := []time.Duration{opts.backoffDelay(1), opts.backoffDelay(2), opts.backoffDelay(3), opts.backoffDelay(4), opts.backoffDelay(10)}
	want := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond, 100 * time.Millisecond}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("backoff[%d] = %v, want %v (schedule=%v)", i+1, got[i], want[i], got)
		}
	}
}

// TestHTTPDeliveryTimeoutRecoveryAndStableID drives the real HTTP sender
// against a local faulty endpoint: the first requests time out because the
// receiver stalls, then the endpoint recovers and accepts the same event ID.
func TestHTTPDeliveryTimeoutRecoveryAndStableID(t *testing.T) {
	configureIntegrationAllowPrivateNetworksOption(t)

	var mu sync.Mutex
	slowRemaining := 2 // first two requests stall past the client timeout
	fixture := newWebhookFixture(t, func(n int, rec recordedWebhookRequest, w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		slow := slowRemaining > 0
		if slow {
			slowRemaining--
		}
		mu.Unlock()

		if slow {
			// Simulate a receiver that accepts the connection but never
			// answers in time. Return when the client gives up.
			select {
			case <-time.After(800 * time.Millisecond):
			case <-r.Context().Done():
			}
			return
		}

		w.WriteHeader(http.StatusOK)
	})

	repo := newFakeDeliveryRepo()
	feed, entries := testWebhookFeedAndEntries()
	eventID, err := EnqueueNewEntries(repo, feed, entries, fixture.server.URL+"/webhook", "signing-secret")
	if err != nil {
		t.Fatal(err)
	}

	opts := fastTestOptions()
	opts.HTTPTimeout = 120 * time.Millisecond
	dispatcher := NewDispatcher(repo, opts)
	dispatcher.Start()
	defer dispatcher.Shutdown()

	delivery := waitForFakeStatus(t, repo, 1, model.WebhookDeliveryStatusSucceeded, 8*time.Second)
	if delivery.Attempts < 3 {
		t.Fatalf("expected at least 3 attempts (2 timeouts + success), got %d", delivery.Attempts)
	}

	requests := fixture.Snapshot()
	if len(requests) != delivery.Attempts {
		t.Fatalf("receiver got %d requests but record reports %d attempts", len(requests), delivery.Attempts)
	}

	counts := fixture.EventIDCounts()
	if len(counts) != 1 || counts[eventID] != len(requests) {
		t.Fatalf("all retries must carry the stable event ID %s; counts=%v", eventID, counts)
	}

	for _, rec := range requests {
		if rec.EventType != NewEntriesEventType {
			t.Fatalf("unexpected event type header %q", rec.EventType)
		}
		expectedSignature := crypto.GenerateSHA256Hmac("signing-secret", rec.Body)
		if rec.Signature != expectedSignature {
			t.Fatal("signature header does not match HMAC over the persisted body")
		}
		var event WebhookNewEntriesEvent
		if err := json.Unmarshal(rec.Body, &event); err != nil {
			t.Fatalf("request body is not valid event JSON: %v", err)
		}
		if event.EventType != NewEntriesEventType || len(event.Entries) != 2 {
			t.Fatalf("wire event body incompatible: %+v", event)
		}
	}
}

// TestHTTPDeliveryDuplicateEventIsDedupedAndSuccessStopsResends simulates a
// response that is lost after the receiver processed the event: the first
// attempt is recorded by the receiver but its response stalls, the queue
// retries with the same event ID, the receiver recognizes the duplicate and
// acknowledges it, and after success no further request is sent.
func TestHTTPDeliveryDuplicateEventIsDedupedAndSuccessStopsResends(t *testing.T) {
	configureIntegrationAllowPrivateNetworksOption(t)

	seenEventIDs := make(map[string]int)
	var mu sync.Mutex
	firstAttempt := true
	fixture := newWebhookFixture(t, func(n int, rec recordedWebhookRequest, w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenEventIDs[rec.EventID]++
		isFirst := firstAttempt
		firstAttempt = false
		mu.Unlock()

		if isFirst {
			// The receiver processed and recorded the event, but the response
			// never reaches the sender within the timeout.
			select {
			case <-time.After(800 * time.Millisecond):
			case <-r.Context().Done():
			}
			return
		}

		// Duplicate delivery of the same stable event: an idempotent receiver
		// accepts it and answers successfully.
		w.Header().Set("X-Webhook-Duplicate", "true")
		w.WriteHeader(http.StatusOK)
	})

	repo := newFakeDeliveryRepo()
	feed, entries := testWebhookFeedAndEntries()
	eventID, err := EnqueueNewEntries(repo, feed, entries, fixture.server.URL+"/webhook", "signing-secret")
	if err != nil {
		t.Fatal(err)
	}

	opts := fastTestOptions()
	opts.HTTPTimeout = 120 * time.Millisecond
	dispatcher := NewDispatcher(repo, opts)
	dispatcher.Start()

	delivery := waitForFakeStatus(t, repo, 1, model.WebhookDeliveryStatusSucceeded, 8*time.Second)
	if delivery.Attempts != 2 {
		t.Fatalf("expected exactly 2 attempts (lost response + duplicate ack), got %d", delivery.Attempts)
	}

	requests := fixture.Snapshot()
	if len(requests) != 2 {
		t.Fatalf("expected 2 receiver requests, got %d", len(requests))
	}
	if requests[0].EventID != eventID || requests[1].EventID != eventID {
		t.Fatal("duplicate retry must reuse the persisted stable event ID")
	}

	mu.Lock()
	uniqueEvents := len(seenEventIDs)
	duplicateHits := seenEventIDs[eventID]
	mu.Unlock()
	if uniqueEvents != 1 || duplicateHits != 2 {
		t.Fatalf("receiver dedup state wrong: unique=%d hits=%d", uniqueEvents, duplicateHits)
	}

	// Keep the loop running for several poll intervals after success and
	// assert the successful record is never sent again.
	before := fixture.RequestCount()
	time.Sleep(300 * time.Millisecond)
	after := fixture.RequestCount()
	if after != before {
		t.Fatalf("successful delivery was resent: requests before=%d after=%d", before, after)
	}

	dispatcher.Shutdown()
}

// TestClientSendsEventIDHeaderOnDirectPath verifies the legacy direct client
// path still signs the unchanged body and now exposes the stable event ID.
func TestClientSendsEventIDHeaderOnDirectPath(t *testing.T) {
	configureIntegrationAllowPrivateNetworksOption(t)

	eventID := "11111111-2222-3333-4444-555555555555"
	fixture := newWebhookFixture(t, func(n int, rec recordedWebhookRequest, w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	feed, entries := testWebhookFeedAndEntries()
	client := NewClient(fixture.server.URL+"/hook", "direct-secret")
	if err := client.SendNewEntriesWebhookEventWithID(feed, entries, eventID); err != nil {
		t.Fatalf("SendNewEntriesWebhookEventWithID returned error: %v", err)
	}

	requests := fixture.Snapshot()
	if len(requests) != 1 {
		t.Fatalf("expected exactly one request, got %d", len(requests))
	}
	rec := requests[0]
	if rec.EventID != eventID {
		t.Fatalf("expected X-Miniflux-Event-ID %q, got %q", eventID, rec.EventID)
	}
	if rec.EventType != NewEntriesEventType {
		t.Fatalf("unexpected event type %q", rec.EventType)
	}
	if rec.Signature != crypto.GenerateSHA256Hmac("direct-secret", rec.Body) {
		t.Fatal("signature mismatch")
	}

	var event WebhookNewEntriesEvent
	if err := json.Unmarshal(rec.Body, &event); err != nil {
		t.Fatalf("body not compatible JSON: %v", err)
	}
	if event.EventType != NewEntriesEventType || event.Feed.ID != 42 || len(event.Entries) != 2 {
		t.Fatalf("event body changed incompatibly: %+v", event)
	}
}
