// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"miniflux.app/v2/internal/crypto"
	"miniflux.app/v2/internal/database"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// webhookAcceptanceDatabaseURL is the PostgreSQL database used by the
// restart/persistence acceptance tests, empty when TEST_DATABASE_URL is not set.
var webhookAcceptanceDatabaseURL string

func TestMain(m *testing.M) {
	if databaseURL := os.Getenv("TEST_DATABASE_URL"); databaseURL != "" {
		db, err := sql.Open("postgres", databaseURL)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Unable to open acceptance database: %v\n", err)
			os.Exit(1)
		}
		if err := database.Migrate(db); err != nil {
			fmt.Fprintf(os.Stderr, "Unable to migrate acceptance database: %v\n", err)
			os.Exit(1)
		}
		if err := db.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "Unable to close acceptance database: %v\n", err)
			os.Exit(1)
		}
		webhookAcceptanceDatabaseURL = databaseURL
	}

	os.Exit(m.Run())
}

func openAcceptanceDB(t *testing.T) *sql.DB {
	t.Helper()

	if webhookAcceptanceDatabaseURL == "" {
		t.Skip("Set TEST_DATABASE_URL to a PostgreSQL database to run the webhook persistence acceptance tests")
	}

	db, err := sql.Open("postgres", webhookAcceptanceDatabaseURL)
	if err != nil {
		t.Fatalf("unable to open database: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	return db
}

// cleanupWebhookDeliveries deletes only the rows owned by a test. The
// PostgreSQL test database is shared by several package test binaries.
func cleanupWebhookDeliveries(t *testing.T, db *sql.DB, eventIDs ...string) {
	t.Helper()

	t.Cleanup(func() {
		for _, eventID := range eventIDs {
			_, _ = db.Exec(`DELETE FROM webhook_deliveries WHERE event_id = $1`, eventID)
		}
	})
}

// scopedDeliveryRepo restricts due listings to a fixed set of event IDs so a
// test dispatcher never processes rows owned by another test or package.
type scopedDeliveryRepo struct {
	*storage.Storage
	allowed map[string]struct{}
}

func (r *scopedDeliveryRepo) ListDueWebhookDeliveries(_ int) (model.WebhookDeliveries, error) {
	all, err := r.Storage.ListDueWebhookDeliveries(1000)
	if err != nil {
		return nil, err
	}

	filtered := make(model.WebhookDeliveries, 0, len(r.allowed))
	for _, delivery := range all {
		if _, ok := r.allowed[delivery.EventID]; ok {
			filtered = append(filtered, delivery)
		}
	}
	return filtered, nil
}

func scopedRepo(store *storage.Storage, eventIDs ...string) DeliveryRepository {
	allowed := make(map[string]struct{}, len(eventIDs))
	for _, eventID := range eventIDs {
		allowed[eventID] = struct{}{}
	}
	return &scopedDeliveryRepo{Storage: store, allowed: allowed}
}

func waitForDeliveryStatus(t *testing.T, store *storage.Storage, eventID, want string, timeout time.Duration) *model.WebhookDelivery {
	t.Helper()

	deadline := time.Now().Add(timeout)
	var last *model.WebhookDelivery
	for time.Now().Before(deadline) {
		delivery, err := store.WebhookDeliveryByEventID(eventID)
		if err == nil {
			last = delivery
			if delivery.Status == want {
				return delivery
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for event %s to reach status %q (last=%+v)", eventID, want, last)
	return nil
}

// outageServer is a local faulty HTTP endpoint whose behavior flips between
// an outage (requests stall past the client timeout) and a healthy receiver.
// It records every request with the stable event ID and the signature.
type outageServer struct {
	server     *httptest.Server
	mu         sync.Mutex
	records    []recordedWebhookRequest
	outage     atomic.Bool
	outageLeft atomic.Int64
}

func newOutageServer(t *testing.T, outageRequests int64) *outageServer {
	t.Helper()

	s := &outageServer{}
	s.outage.Store(true)
	s.outageLeft.Store(outageRequests)
	s.server = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.server.Close)
	return s
}

func (s *outageServer) handle(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}

	rec := recordedWebhookRequest{
		EventID:   r.Header.Get(EventIDHeader),
		EventType: r.Header.Get("X-Miniflux-Event-Type"),
		Signature: r.Header.Get("X-Miniflux-Signature"),
		Body:      body,
	}

	s.mu.Lock()
	s.records = append(s.records, rec)
	s.mu.Unlock()

	if s.outage.Load() && s.outageLeft.Add(-1) >= 0 {
		// The receiver is briefly unavailable in the sense that it accepts
		// the request but never responds in time. Stop waiting as soon as
		// the client gives up and cancels the request.
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
		return
	}

	w.WriteHeader(http.StatusOK)
}

func (s *outageServer) Recover() {
	s.outage.Store(false)
}

func (s *outageServer) Snapshot() []recordedWebhookRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedWebhookRequest(nil), s.records...)
}

func (s *outageServer) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.records)
}

// TestWebhookAcceptanceTimeoutRecoveryRestartAndDedup exercises the complete
// acceptance scenario requested for the feature:
//   - the receiver times out while it is unavailable;
//   - the queue retries with exponential backoff;
//   - the process is "restarted" by replacing the storage handle and
//     dispatcher over the same PostgreSQL database;
//   - the recovered receiver gets the same stable event ID and the event is
//     delivered exactly once in the terminal sense (no resend after success);
//   - every request keeps the original signature and event body compatible.
func TestWebhookAcceptanceTimeoutRecoveryRestartAndDedup(t *testing.T) {
	configureIntegrationAllowPrivateNetworksOption(t)

	db := openAcceptanceDB(t)

	faulty := newOutageServer(t, 2)
	feed, entries := testWebhookFeedAndEntries()
	const signingSecret = "acceptance-signing-secret"

	// Process A enqueues the event and performs one synchronous sweep while
	// the receiver is timing out. The retry state is committed to PostgreSQL.
	storeA := storage.NewStorage(db)
	eventID, err := EnqueueNewEntries(storeA, feed, entries, faulty.server.URL+"/webhook", signingSecret)
	if err != nil {
		t.Fatalf("enqueue failed: %v", err)
	}
	cleanupWebhookDeliveries(t, db, eventID)

	opts := fastTestOptions()
	opts.HTTPTimeout = 120 * time.Millisecond
	opts.PollInterval = 10 * time.Millisecond
	opts.InitialBackoff = 5 * time.Millisecond
	opts.MaxBackoff = 50 * time.Millisecond
	opts.MaxAttempts = 20

	dispatcherA := NewDispatcher(scopedRepo(storeA, eventID), opts)
	if processed := dispatcherA.ProcessOnce(context.Background()); processed != 1 {
		t.Fatalf("expected exactly one scoped due record in the first sweep, got %d", processed)
	}

	afterFirstAttempt := waitForDeliveryStatus(t, storeA, eventID, model.WebhookDeliveryStatusPending, 2*time.Second)
	if afterFirstAttempt.Attempts < 1 || afterFirstAttempt.LastError == "" {
		t.Fatalf("expected a persisted failed attempt with last error, got %+v", afterFirstAttempt)
	}

	// Simulate process restart: discard dispatcher A (no background loop was
	// started) and bring the receiver back. A brand-new connection pool and
	// dispatcher represent the restarted process resuming from the database.
	faulty.Recover()

	dbAfterRestart, err := sql.Open("postgres", webhookAcceptanceDatabaseURL)
	if err != nil {
		t.Fatalf("unable to open post-restart database handle: %v", err)
	}
	t.Cleanup(func() { dbAfterRestart.Close() })

	storeB := storage.NewStorage(dbAfterRestart)
	dispatcherB := NewDispatcher(scopedRepo(storeB, eventID), opts)
	dispatcherB.Start()
	defer dispatcherB.Shutdown()

	final := waitForDeliveryStatus(t, storeB, eventID, model.WebhookDeliveryStatusSucceeded, 15*time.Second)
	if final.DeliveredAt == nil {
		t.Fatal("expected delivered_at to be set on the terminal success state")
	}
	if final.Attempts < 2 {
		t.Fatalf("expected attempts across the restart boundary, got %d", final.Attempts)
	}

	// The successful record must not be sent again while the loop keeps running.
	beforeResendCheck := faulty.Count()
	time.Sleep(400 * time.Millisecond)
	if after := faulty.Count(); after != beforeResendCheck {
		t.Fatalf("successful event was resent after success: requests %d -> %d", beforeResendCheck, after)
	}

	requests := faulty.Snapshot()
	if len(requests) != final.Attempts {
		t.Fatalf("receiver saw %d requests but record attempts=%d", len(requests), final.Attempts)
	}

	eventIDs := make(map[string]int)
	for _, rec := range requests {
		eventIDs[rec.EventID]++

		if rec.EventID != eventID {
			t.Fatalf("stable event ID changed across restart/retries: want %q got %q", eventID, rec.EventID)
		}
		if rec.EventType != NewEntriesEventType {
			t.Fatalf("unexpected event type header %q", rec.EventType)
		}
		if rec.Signature != crypto.GenerateSHA256Hmac(signingSecret, rec.Body) {
			t.Fatal("signature does not match the original signing secret and persisted body")
		}

		var event WebhookNewEntriesEvent
		if err := json.Unmarshal(rec.Body, &event); err != nil {
			t.Fatalf("receiver body is not the compatible event JSON: %v", err)
		}
		if event.EventType != NewEntriesEventType || event.Feed == nil || event.Feed.ID != feed.ID {
			t.Fatalf("event body incompatible after restart: %+v", event)
		}
		if len(event.Entries) != len(entries) || event.Entries[0].Title != entries[0].Title {
			t.Fatalf("event entries changed after restart: %+v", event.Entries)
		}
	}

	if len(eventIDs) != 1 || eventIDs[eventID] != len(requests) {
		t.Fatalf("receiver dedup view wrong: %v", eventIDs)
	}

	counts, err := storeB.CountWebhookDeliveriesByStatus()
	if err != nil {
		t.Fatalf("unable to read delivery stats: %v", err)
	}
	if counts[model.WebhookDeliveryStatusSucceeded] < 1 {
		t.Fatalf("expected the restarted event among succeeded deliveries, got %v", counts)
	}
}

// TestWebhookAcceptancePermanentFailureDoesNotBlockLaterEvents verifies that a
// permanently failing endpoint reaches the failed terminal state after one
// attempt (4xx) while a second event destined for a healthy endpoint is
// delivered in the same queue sweep.
func TestWebhookAcceptancePermanentFailureDoesNotBlockLaterEvents(t *testing.T) {
	configureIntegrationAllowPrivateNetworksOption(t)

	db := openAcceptanceDB(t)
	store := storage.NewStorage(db)

	failingServer := newStatusServer(t, http.StatusNotFound)
	healthyServer := newStatusServer(t, http.StatusOK)

	feed, entries := testWebhookFeedAndEntries()

	failedEventID, err := EnqueueNewEntries(store, feed, entries, failingServer.URL()+"/hook", "secret")
	if err != nil {
		t.Fatal(err)
	}
	succeededEventID, err := EnqueueNewEntries(store, feed, entries, healthyServer.URL()+"/hook", "secret")
	if err != nil {
		t.Fatal(err)
	}
	cleanupWebhookDeliveries(t, db, failedEventID, succeededEventID)

	dispatcher := NewDispatcher(scopedRepo(store, failedEventID, succeededEventID), fastTestOptions())
	dispatcher.Start()
	defer dispatcher.Shutdown()

	failedRecord := waitForDeliveryStatus(t, store, failedEventID, model.WebhookDeliveryStatusFailed, 10*time.Second)
	succeededRecord := waitForDeliveryStatus(t, store, succeededEventID, model.WebhookDeliveryStatusSucceeded, 10*time.Second)

	if failedRecord.Attempts != 1 {
		t.Fatalf("404 is permanent and must be attempted once, got %d attempts", failedRecord.Attempts)
	}
	if failedRecord.LastError == "" || !strings.Contains(failedRecord.LastError, "404") {
		t.Fatalf("failed record should retain the status error, got %q", failedRecord.LastError)
	}
	if failingServer.Count() != 1 {
		t.Fatalf("permanently failing endpoint should receive exactly one request, got %d", failingServer.Count())
	}
	if succeededRecord.Attempts != 1 {
		t.Fatalf("healthy event should succeed on the first attempt, got %d", succeededRecord.Attempts)
	}
	if healthyServer.Count() != 1 {
		t.Fatalf("healthy endpoint should receive exactly one request, got %d", healthyServer.Count())
	}

	counts, err := store.CountWebhookDeliveriesByStatus()
	if err != nil {
		t.Fatal(err)
	}
	if counts[model.WebhookDeliveryStatusFailed] < 1 || counts[model.WebhookDeliveryStatusSucceeded] < 1 {
		t.Fatalf("expected the test's terminal records in status counts, got %v", counts)
	}
}

// statusServer is a minimal recording endpoint that always replies with the
// configured status code.
type statusServer struct {
	server *httptest.Server
	mu     sync.Mutex
	count  int
}

func newStatusServer(t *testing.T, statusCode int) *statusServer {
	t.Helper()

	s := &statusServer{}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		s.mu.Lock()
		s.count++
		s.mu.Unlock()
		w.WriteHeader(statusCode)
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *statusServer) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.count
}

func (s *statusServer) URL() string {
	return s.server.URL
}
