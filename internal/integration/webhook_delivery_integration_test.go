// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"miniflux.app/v2/internal/crypto"
	"miniflux.app/v2/internal/database"
	"miniflux.app/v2/internal/integration/webhook"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

var integrationWebhookTestDatabaseURL string

func TestMain(m *testing.M) {
	if databaseURL := os.Getenv("TEST_DATABASE_URL"); databaseURL != "" {
		db, err := sql.Open("postgres", databaseURL)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Unable to open integration webhook test database: %v\n", err)
			os.Exit(1)
		}
		if err := database.Migrate(db); err != nil {
			fmt.Fprintf(os.Stderr, "Unable to migrate integration webhook test database: %v\n", err)
			os.Exit(1)
		}
		_ = db.Close()
		integrationWebhookTestDatabaseURL = databaseURL
	}

	os.Exit(m.Run())
}

// scopedWebhookRepo restricts the dispatcher's due listing to the single
// event created by this test, since the database is shared across packages.
type scopedWebhookRepo struct {
	*storage.Storage
	eventID string
}

func (r *scopedWebhookRepo) ListDueWebhookDeliveries(_ int) (model.WebhookDeliveries, error) {
	all, err := r.Storage.ListDueWebhookDeliveries(1000)
	if err != nil {
		return nil, err
	}
	for _, delivery := range all {
		if delivery.EventID == r.eventID {
			return model.WebhookDeliveries{delivery}, nil
		}
	}
	return model.WebhookDeliveries{}, nil
}

// TestPushEntriesWithStoreQueuesAndDeliversWebhook verifies the production
// wiring: the feed refresh fan-out persists a durable webhook delivery with
// the feed-level URL override, and the dispatcher delivers it to a local HTTP
// endpoint with the stable event ID, the compatible body and a valid signature.
func TestPushEntriesWithStoreQueuesAndDeliversWebhook(t *testing.T) {
	if integrationWebhookTestDatabaseURL == "" {
		t.Skip("Set TEST_DATABASE_URL to a PostgreSQL database to run the integration webhook wiring test")
	}

	configureIntegrationAllowPrivateNetworksOption(t)

	db, err := sql.Open("postgres", integrationWebhookTestDatabaseURL)
	if err != nil {
		t.Fatalf("unable to open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	var (
		mu           sync.Mutex
		gotEventID   string
		gotSig       string
		gotBody      []byte
		requestCount int
	)

	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotEventID = r.Header.Get(webhook.EventIDHeader)
		gotSig = r.Header.Get("X-Miniflux-Signature")
		gotBody = body
		requestCount++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()

	store := storage.NewStorage(db)

	// The feed-level WebhookURL must take precedence over the user-level URL.
	feedWebhookURL := receiver.URL + "/feed-webhook"
	feed := &model.Feed{
		ID:         9001,
		UserID:     9001,
		Title:      "Wired Feed",
		FeedURL:    "https://example.org/wired.xml",
		SiteURL:    "https://example.org",
		Category:   &model.Category{ID: 9001, Title: "Wired Category"},
		WebhookURL: feedWebhookURL,
	}
	entries := model.Entries{
		&model.Entry{ID: 9101, UserID: 9001, FeedID: 9001, Title: "Wired article", URL: "https://example.org/wired"},
	}
	settings := &model.Integration{
		UserID:         9001,
		WebhookEnabled: true,
		WebhookURL:     "http://user-level.example.invalid/hook",
		WebhookSecret:  "wired-signing-secret",
	}

	PushEntriesWithStore(store, feed, entries, settings)

	// The enqueued row is identified by the unique receiver URL.
	var eventID string
	if err := db.QueryRow(
		`SELECT event_id FROM webhook_deliveries WHERE webhook_url = $1 ORDER BY id DESC LIMIT 1`,
		feedWebhookURL,
	).Scan(&eventID); err != nil {
		t.Fatalf("expected a persisted webhook delivery for the feed URL: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM webhook_deliveries WHERE event_id = $1`, eventID)
	})

	queued, err := store.WebhookDeliveryByEventID(eventID)
	if err != nil {
		t.Fatalf("unable to fetch queued delivery: %v", err)
	}
	if queued.WebhookURL != feedWebhookURL {
		t.Fatalf("feed-level webhook URL override not used: %q", queued.WebhookURL)
	}
	if queued.WebhookSecret != "wired-signing-secret" {
		t.Fatalf("webhook secret not persisted: %q", queued.WebhookSecret)
	}

	opts := webhook.Options{
		PollInterval:   5 * time.Millisecond,
		BatchSize:      10,
		MaxAttempts:    5,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     10 * time.Millisecond,
		HTTPTimeout:    5 * time.Second,
	}
	dispatcher := webhook.NewDispatcher(&scopedWebhookRepo{Storage: store, eventID: eventID}, opts)
	dispatcher.Start()
	defer dispatcher.Shutdown()

	deadline := time.Now().Add(10 * time.Second)
	var final *model.WebhookDelivery
	for time.Now().Before(deadline) {
		final, err = store.WebhookDeliveryByEventID(eventID)
		if err == nil && final.Status == model.WebhookDeliveryStatusSucceeded {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if final == nil || final.Status != model.WebhookDeliveryStatusSucceeded {
		t.Fatalf("expected queued event to be delivered, final=%+v err=%v", final, err)
	}
	if final.Attempts != 1 {
		t.Fatalf("healthy receiver should succeed on the first attempt, got %d attempts", final.Attempts)
	}

	mu.Lock()
	defer mu.Unlock()

	if requestCount != 1 {
		t.Fatalf("expected exactly one receiver request, got %d", requestCount)
	}
	if gotEventID != eventID {
		t.Fatalf("receiver event ID %q does not match persisted %q", gotEventID, eventID)
	}
	if gotSig != crypto.GenerateSHA256Hmac("wired-signing-secret", gotBody) {
		t.Fatal("signature mismatch between receiver header and persisted secret/body")
	}

	var event webhook.WebhookNewEntriesEvent
	if err := json.Unmarshal(gotBody, &event); err != nil {
		t.Fatalf("receiver body is not compatible event JSON: %v", err)
	}
	if event.EventType != webhook.NewEntriesEventType {
		t.Fatalf("unexpected event type %q", event.EventType)
	}
	if event.Feed == nil || event.Feed.ID != 9001 || event.Feed.Title != "Wired Feed" {
		t.Fatalf("feed payload wrong: %+v", event.Feed)
	}
	if len(event.Entries) != 1 || event.Entries[0].ID != 9101 || event.Entries[0].Title != "Wired article" {
		t.Fatalf("entries payload wrong: %+v", event.Entries)
	}
}
