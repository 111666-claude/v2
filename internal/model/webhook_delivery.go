// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package model

import "time"

// Webhook delivery statuses. A row starts as pending and reaches a terminal
// state either by a successful HTTP response or by exhausting the finite
// retry policy (or by hitting a permanent client error).
const (
	WebhookDeliveryStatusPending   = "pending"
	WebhookDeliveryStatusSucceeded = "succeeded"
	WebhookDeliveryStatusFailed    = "failed"
)

// Webhook event types persisted by the delivery queue.
const (
	WebhookDeliveryEventTypeNewEntries = "new_entries"
	WebhookDeliveryEventTypeSaveEntry  = "save_entry"
)

// WebhookDelivery is a persisted, at-least-once webhook delivery attempt.
// The payload is the exact JSON request body that was signed when the event
// was enqueued; it is re-sent verbatim on every retry so the signature and
// the event body stay compatible with receivers built for the direct call.
type WebhookDelivery struct {
	ID            int64
	EventID       string
	UserID        int64
	FeedID        int64
	EventType     string
	WebhookURL    string
	WebhookSecret string
	Payload       string
	Status        string
	Attempts      int
	LastError     string
	NextAttemptAt time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
	DeliveredAt   *time.Time
}

// WebhookDeliveries is a list of webhook deliveries.
type WebhookDeliveries []*WebhookDelivery
