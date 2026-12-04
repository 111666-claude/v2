// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/crypto"
	"miniflux.app/v2/internal/integration/webhook"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// cleanupFlowFixedNow is the fixed clock shared by every date in the cleanup flow test.
var cleanupFlowFixedNow = time.Date(2026, 2, 10, 8, 0, 0, 0, time.UTC)

type recordedWebhookRequest struct {
	eventType string
	signature string
	body      []byte
}

type cleanupWebhookReceiver struct {
	server   *httptest.Server
	failNext bool
	requests []recordedWebhookRequest
}

func newCleanupWebhookReceiver(t *testing.T) *cleanupWebhookReceiver {
	t.Helper()

	receiver := &cleanupWebhookReceiver{}
	receiver.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("Unable to read webhook request body: %v", err)
		}
		receiver.requests = append(receiver.requests, recordedWebhookRequest{
			eventType: request.Header.Get("X-Miniflux-Event-Type"),
			signature: request.Header.Get("X-Miniflux-Signature"),
			body:      body,
		})
		if receiver.failNext {
			writer.WriteHeader(http.StatusInternalServerError)
			return
		}
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(receiver.server.Close)
	return receiver
}

func (r *cleanupWebhookReceiver) lastPayload(t *testing.T) *webhook.WebhookEntryCleanupEvent {
	t.Helper()

	if len(r.requests) == 0 {
		t.Fatal("Expected at least one webhook request")
	}

	var payload webhook.WebhookEntryCleanupEvent
	if err := json.Unmarshal(r.requests[len(r.requests)-1].body, &payload); err != nil {
		t.Fatalf("Unable to decode webhook payload: %v", err)
	}
	return &payload
}

func useFixedClock(t *testing.T) {
	t.Helper()

	previousTimeNow := timeNow
	timeNow = func() time.Time { return cleanupFlowFixedNow }
	t.Cleanup(func() { timeNow = previousTimeNow })
}

func configureCleanupWebhookOptions(t *testing.T, webhookURL string) {
	t.Helper()

	t.Setenv("CLEANUP_ARCHIVE_WEBHOOK_URL", webhookURL)
	t.Setenv("CLEANUP_ARCHIVE_WEBHOOK_SECRET", "cleanup-secret")
	t.Setenv("CLEANUP_ARCHIVE_READ_DAYS", "60")
	t.Setenv("CLEANUP_ARCHIVE_UNREAD_DAYS", "180")
	t.Setenv("INTEGRATION_ALLOW_PRIVATE_NETWORKS", "1")

	configParser := config.NewConfigParser()
	parsedOptions, err := configParser.ParseEnvironmentVariables()
	if err != nil {
		t.Fatalf("Unable to configure test options: %v", err)
	}

	previousOptions := config.Opts
	config.Opts = parsedOptions
	t.Cleanup(func() { config.Opts = previousOptions })
}

func insertCleanupFlowEntry(t *testing.T, db *sql.DB, userID, feedID int64, title string, createdAt time.Time, status string, starred bool) int64 {
	t.Helper()

	var entryID int64
	err := db.QueryRow(`
		INSERT INTO entries (user_id, feed_id, hash, published_at, title, url, status, starred, created_at, changed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $4, $4)
		RETURNING id`,
		userID, feedID, crypto.GenerateRandomStringHex(16), createdAt, title, "https://example.org/articles/"+title, status, starred,
	).Scan(&entryID)
	if err != nil {
		t.Fatal(err)
	}
	return entryID
}

func cleanupFlowEntryExists(t *testing.T, db *sql.DB, entryID int64) bool {
	t.Helper()

	var exists bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM entries WHERE id=$1)`, entryID).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

func TestCleanupWebhookFlowWithFixedClockAndLocalReceiver(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("Set TEST_DATABASE_URL to a migrated PostgreSQL database to run cleanup integration tests")
	}

	db, err := sql.Open("postgres", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	receiver := newCleanupWebhookReceiver(t)
	configureCleanupWebhookOptions(t, receiver.server.URL)
	useFixedClock(t)

	// Seed a user with a feed and entries placed around the fixed 60-day read cutoff.
	var userID, categoryID, feedID int64
	if err := db.QueryRow(`INSERT INTO users (username) VALUES ($1) RETURNING id`, "cleanup_flow_user_"+crypto.GenerateRandomStringHex(10)).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := db.Exec(`DELETE FROM users WHERE id=$1`, userID); err != nil {
			t.Errorf("Unable to remove user %d: %v", userID, err)
		}
	}()
	if err := db.QueryRow(`INSERT INTO categories (user_id, title) VALUES ($1, 'Cleanup') RETURNING id`, userID).Scan(&categoryID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(
		`INSERT INTO feeds (user_id, category_id, title, feed_url, site_url) VALUES ($1, $2, 'Cleanup', 'https://example.org/feed.xml', 'https://example.org/') RETURNING id`,
		userID, categoryID,
	).Scan(&feedID); err != nil {
		t.Fatal(err)
	}

	oldDate := cleanupFlowFixedNow.Add(-90 * 24 * time.Hour)
	oldReadEntryID := insertCleanupFlowEntry(t, db, userID, feedID, "old-read", oldDate, model.EntryStatusRead, false)
	starredEntryID := insertCleanupFlowEntry(t, db, userID, feedID, "old-starred", oldDate, model.EntryStatusRead, true)
	recentEntryID := insertCleanupFlowEntry(t, db, userID, feedID, "recent-read", cleanupFlowFixedNow.Add(-10*24*time.Hour), model.EntryStatusRead, false)
	unreadEntryID := insertCleanupFlowEntry(t, db, userID, feedID, "old-unread", oldDate, model.EntryStatusUnread, false)

	store := storage.NewStorage(db)

	// First cleanup run: the receiver is down, the entry must be kept for a retry.
	receiver.failNext = true
	runCleanupTasks(store)

	if len(receiver.requests) != 1 {
		t.Fatalf("Expected exactly one webhook request, got %d", len(receiver.requests))
	}
	if !cleanupFlowEntryExists(t, db, oldReadEntryID) {
		t.Fatal("Entry must be kept when the cleanup webhook fails")
	}

	payload := receiver.lastPayload(t)
	if payload.EventType != webhook.EntryCleanupEventType {
		t.Errorf("Expected event type %q, got %q", webhook.EntryCleanupEventType, payload.EventType)
	}
	if payload.Entry == nil || payload.Entry.ID != oldReadEntryID || payload.Entry.UserID != userID ||
		payload.Entry.Title != "old-read" || payload.Entry.URL != "https://example.org/articles/old-read" {
		t.Errorf("Unexpected webhook payload: %+v", payload.Entry)
	}
	if receiver.requests[0].eventType != webhook.EntryCleanupEventType {
		t.Errorf("Expected event type header %q, got %q", webhook.EntryCleanupEventType, receiver.requests[0].eventType)
	}
	expectedSignature := crypto.GenerateSHA256Hmac("cleanup-secret", receiver.requests[0].body)
	if receiver.requests[0].signature != expectedSignature {
		t.Error("Invalid webhook signature")
	}

	// Second cleanup run: the receiver is back, the pending entry is announced
	// again (retry) and then deleted.
	receiver.failNext = false
	runCleanupTasks(store)

	if len(receiver.requests) != 2 {
		t.Fatalf("Expected the failed entry to be retried once, got %d requests", len(receiver.requests))
	}
	if retryPayload := receiver.lastPayload(t); retryPayload.Entry == nil || retryPayload.Entry.ID != oldReadEntryID {
		t.Errorf("Expected the retry to announce entry %d, got %+v", oldReadEntryID, retryPayload.Entry)
	}
	if cleanupFlowEntryExists(t, db, oldReadEntryID) {
		t.Error("Entry must be deleted once the cleanup webhook has accepted it")
	}

	// Third cleanup run: nothing left to announce, repeated cleanups must not
	// send duplicates.
	runCleanupTasks(store)

	if len(receiver.requests) != 2 {
		t.Fatalf("Expected no duplicate webhook requests, got %d", len(receiver.requests))
	}

	// Starred, recent and unread entries were never announced and never deleted.
	for _, entryID := range []int64{starredEntryID, recentEntryID, unreadEntryID} {
		if !cleanupFlowEntryExists(t, db, entryID) {
			t.Errorf("Protected entry %d must not be deleted", entryID)
		}
	}
	for _, recorded := range receiver.requests {
		var sent webhook.WebhookEntryCleanupEvent
		if err := json.Unmarshal(recorded.body, &sent); err != nil {
			t.Fatalf("Unable to decode webhook payload: %v", err)
		}
		if sent.Entry != nil && slices.Contains([]int64{starredEntryID, recentEntryID, unreadEntryID}, sent.Entry.ID) {
			t.Errorf("Protected entry %d must never be announced", sent.Entry.ID)
		}
	}
}

func TestSendCleanupWebhookEventsKeepsFailedEntriesPending(t *testing.T) {
	t.Setenv("INTEGRATION_ALLOW_PRIVATE_NETWORKS", "1")

	configParser := config.NewConfigParser()
	parsedOptions, err := configParser.ParseEnvironmentVariables()
	if err != nil {
		t.Fatalf("Unable to configure test options: %v", err)
	}
	previousOptions := config.Opts
	config.Opts = parsedOptions
	t.Cleanup(func() { config.Opts = previousOptions })

	receiver := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		var payload webhook.WebhookEntryCleanupEvent
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Errorf("Unable to decode webhook payload: %v", err)
		}
		if payload.Entry != nil && payload.Entry.ID == 2 {
			writer.WriteHeader(http.StatusBadGateway)
			return
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()

	entries := model.Entries{
		{ID: 1, UserID: 10, Title: "first", URL: "https://example.org/1"},
		{ID: 2, UserID: 10, Title: "second", URL: "https://example.org/2"},
		{ID: 3, UserID: 10, Title: "third", URL: "https://example.org/3"},
	}

	notified := sendCleanupWebhookEvents(webhook.NewClient(receiver.URL, ""), entries)

	if !slices.Equal(notified, []int64{1, 3}) {
		t.Fatalf("Expected entries 1 and 3 to be marked as notified, got %v", notified)
	}
}
