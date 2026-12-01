// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"testing"
	"time"

	"miniflux.app/v2/internal/crypto"
	"miniflux.app/v2/internal/model"
)

func newTestWebhookDelivery(eventID string, nextAttemptAt time.Time) *model.WebhookDelivery {
	return &model.WebhookDelivery{
		EventID:       eventID,
		UserID:        1,
		FeedID:        1,
		EventType:     model.WebhookDeliveryEventTypeNewEntries,
		WebhookURL:    "http://webhook.example/hook",
		WebhookSecret: "secret",
		Payload:       `{"event_type":"new_entries"}`,
		Status:        model.WebhookDeliveryStatusPending,
		NextAttemptAt: nextAttemptAt,
	}
}

func TestWebhookDeliveryLifecycle(t *testing.T) {
	db := openTestDatabase(t)
	store := NewStorage(db)

	eventID := crypto.GenerateUUID()
	futureEventID := crypto.GenerateUUID()
	oldEventID := crypto.GenerateUUID()

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM webhook_deliveries WHERE event_id IN ($1, $2, $3)`, eventID, futureEventID, oldEventID)
	})

	delivery := newTestWebhookDelivery(eventID, time.Now().Add(-time.Minute))

	if err := store.CreateWebhookDelivery(delivery); err != nil {
		t.Fatalf("CreateWebhookDelivery returned error: %v", err)
	}
	if delivery.ID == 0 || delivery.CreatedAt.IsZero() {
		t.Fatal("CreateWebhookDelivery did not write back the generated id/timestamps")
	}

	fetched, err := store.WebhookDeliveryByEventID(eventID)
	if err != nil {
		t.Fatalf("WebhookDeliveryByEventID returned error: %v", err)
	}
	if fetched.Payload != delivery.Payload || fetched.WebhookURL != delivery.WebhookURL {
		t.Fatalf("fetched delivery does not match created one: %+v", fetched)
	}

	due, err := store.ListDueWebhookDeliveries(100)
	if err != nil {
		t.Fatalf("ListDueWebhookDeliveries returned error: %v", err)
	}
	foundDue := false
	for _, candidate := range due {
		if candidate.EventID == eventID {
			foundDue = true
		}
		if candidate.EventID == futureEventID {
			t.Fatal("a future-dated delivery must not be due")
		}
	}
	if !foundDue {
		t.Fatal("expected the past-dated delivery in the due list")
	}

	futureDelivery := newTestWebhookDelivery(futureEventID, time.Now().Add(time.Hour))
	if err := store.CreateWebhookDelivery(futureDelivery); err != nil {
		t.Fatal(err)
	}

	if err := store.MarkWebhookDeliveryRetry(delivery.ID, 2, "timeout", time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("MarkWebhookDeliveryRetry returned error: %v", err)
	}
	updated, err := store.WebhookDeliveryByEventID(eventID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != model.WebhookDeliveryStatusPending || updated.Attempts != 2 || updated.LastError != "timeout" {
		t.Fatalf("retry state not persisted: %+v", updated)
	}

	if err := store.MarkWebhookDeliverySucceeded(delivery.ID, 3); err != nil {
		t.Fatalf("MarkWebhookDeliverySucceeded returned error: %v", err)
	}
	succeeded, err := store.WebhookDeliveryByEventID(eventID)
	if err != nil {
		t.Fatal(err)
	}
	if succeeded.Status != model.WebhookDeliveryStatusSucceeded || succeeded.Attempts != 3 || succeeded.DeliveredAt == nil {
		t.Fatalf("success state not persisted: %+v", succeeded)
	}

	if err := store.MarkWebhookDeliveryFailed(futureDelivery.ID, 1, "404"); err != nil {
		t.Fatalf("MarkWebhookDeliveryFailed returned error: %v", err)
	}
	failed, err := store.WebhookDeliveryByEventID(futureEventID)
	if err != nil {
		t.Fatal(err)
	}
	if failed.Status != model.WebhookDeliveryStatusFailed || failed.Attempts != 1 {
		t.Fatalf("failure state not persisted: %+v", failed)
	}

	counts, err := store.CountWebhookDeliveriesByStatus()
	if err != nil {
		t.Fatalf("CountWebhookDeliveriesByStatus returned error: %v", err)
	}
	if counts[model.WebhookDeliveryStatusSucceeded] < 1 || counts[model.WebhookDeliveryStatusFailed] < 1 {
		t.Fatalf("expected at least the test's terminal records in counts, got %v", counts)
	}

	// Insert an old terminal row directly and verify the retention delete only
	// removes records older than the cutoff, leaving recent rows untouched.
	if _, err := db.Exec(`
		INSERT INTO webhook_deliveries
			(event_id, user_id, feed_id, event_type, webhook_url, payload,
			 status, attempts, updated_at)
		VALUES ($1, 1, 1, 'new_entries', 'http://webhook.example/old', '{}',
			'succeeded', 1, now() - interval '60 days')
	`, oldEventID); err != nil {
		t.Fatalf("unable to insert old delivery: %v", err)
	}

	removed, err := store.DeleteOldWebhookDeliveries(time.Now().Add(-30 * 24 * time.Hour))
	if err != nil {
		t.Fatalf("DeleteOldWebhookDeliveries returned error: %v", err)
	}
	if removed < 1 {
		t.Fatalf("expected the 60-day-old record to be removed, got %d", removed)
	}
	if _, err := store.WebhookDeliveryByEventID(oldEventID); err == nil {
		t.Fatal("the old delivery should have been deleted")
	}
	if _, err := store.WebhookDeliveryByEventID(eventID); err != nil {
		t.Fatalf("recent succeeded record must be retained: %v", err)
	}
	if _, err := store.WebhookDeliveryByEventID(futureEventID); err != nil {
		t.Fatalf("recent failed record must be retained: %v", err)
	}
}

func TestWebhookDeliveryEventIDIsUnique(t *testing.T) {
	db := openTestDatabase(t)
	store := NewStorage(db)

	eventID := crypto.GenerateUUID()
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM webhook_deliveries WHERE event_id = $1`, eventID)
	})

	first := newTestWebhookDelivery(eventID, time.Now())
	if err := store.CreateWebhookDelivery(first); err != nil {
		t.Fatalf("first insert failed: %v", err)
	}

	duplicate := newTestWebhookDelivery(eventID, time.Now())
	if err := store.CreateWebhookDelivery(duplicate); err == nil {
		t.Fatal("expected a unique-constraint error for a duplicate event ID, got nil")
	}
}
