// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package webhook // import "miniflux.app/v2/internal/integration/webhook"

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"miniflux.app/v2/internal/crypto"
	"miniflux.app/v2/internal/http/client"
	"miniflux.app/v2/internal/model"
)

const (
	NewEntriesEventType = "new_entries"
	SaveEntryEventType  = "save_entry"

	// EventIDHeader carries the stable, per-event identifier used by the
	// receiver to deduplicate retries and redeliveries. The same value is
	// persisted with the delivery record and reused on every attempt.
	EventIDHeader = "X-Miniflux-Event-ID"
)

// HTTPStatusError is returned when the webhook receiver answered with a
// status code greater than or equal to 400.
type HTTPStatusError struct {
	StatusCode int
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("webhook: incorrect response status code %d", e.StatusCode)
}

type Client struct {
	webhookURL    string
	webhookSecret string
}

func NewClient(webhookURL, webhookSecret string) *Client {
	return &Client{webhookURL, webhookSecret}
}

func (c *Client) SendSaveEntryWebhookEvent(entry *model.Entry) error {
	return c.makeRequest(SaveEntryEventType, crypto.GenerateUUID(), NewSaveEntryEvent(entry))
}

// SendNewEntriesWebhookEvent sends a new-entries event with a freshly
// generated event ID. Callers that persist deliveries use
// SendNewEntriesWebhookEventWithID instead so retries keep a stable ID.
func (c *Client) SendNewEntriesWebhookEvent(feed *model.Feed, entries model.Entries) error {
	if len(entries) == 0 {
		return nil
	}

	return c.makeRequest(NewEntriesEventType, crypto.GenerateUUID(), NewNewEntriesEvent(feed, entries))
}

// SendNewEntriesWebhookEventWithID sends a new-entries event tagged with the
// given stable event ID. The request body and signature are produced exactly
// as for the direct send path.
func (c *Client) SendNewEntriesWebhookEventWithID(feed *model.Feed, entries model.Entries, eventID string) error {
	if len(entries) == 0 {
		return nil
	}

	return c.makeRequest(NewEntriesEventType, eventID, NewNewEntriesEvent(feed, entries))
}

func (c *Client) makeRequest(eventType, eventID string, payload any) error {
	if c.webhookURL == "" {
		return errors.New(`webhook: missing webhook URL`)
	}

	requestBody, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("webhook: unable to encode request body: %v", err)
	}

	return PostRequestBody(context.Background(), c.webhookURL, c.webhookSecret, eventType, eventID, requestBody, 0)
}

// PostRequestBody signs and posts an already-marshaled event body. It is the
// single HTTP path used by both the direct client and the persistent delivery
// dispatcher, so headers, signature and error redaction stay identical. A
// zero timeout keeps the HTTP client default; a non-zero context/timeout lets
// the dispatcher bound individual attempts.
func PostRequestBody(ctx context.Context, webhookURL, webhookSecret, eventType, eventID string, requestBody []byte, timeout time.Duration) error {
	if webhookURL == "" {
		return errors.New(`webhook: missing webhook URL`)
	}

	requestBuilder := client.NewRequestBuilder(webhookURL).
		WithMethod(http.MethodPost).
		WithSecretEndpoint().
		WithJSONBody(requestBody).
		WithHeader("X-Miniflux-Signature", crypto.GenerateSHA256Hmac(webhookSecret, requestBody)).
		WithHeader("X-Miniflux-Event-Type", eventType).
		WithHeader(EventIDHeader, eventID)

	if timeout > 0 {
		requestBuilder = requestBuilder.WithTimeout(timeout)
	}

	if ctx != nil {
		requestBuilder = requestBuilder.WithContext(ctx)
	}

	response, err := requestBuilder.Do()
	if err != nil {
		return fmt.Errorf("webhook: %w", err)
	}
	defer response.Body.Close()

	if response.StatusCode >= http.StatusBadRequest {
		return &HTTPStatusError{StatusCode: response.StatusCode}
	}

	return nil
}

// NewNewEntriesEvent builds the wire event for a batch of newly saved entries.
// The mapping is shared by the direct send path and the persistent enqueue
// path so both produce byte-identical event bodies.
func NewNewEntriesEvent(feed *model.Feed, entries model.Entries) *WebhookNewEntriesEvent {
	webhookEntries := make([]*WebhookEntry, 0, len(entries))
	for _, entry := range entries {
		webhookEntries = append(webhookEntries, &WebhookEntry{
			ID:          entry.ID,
			UserID:      entry.UserID,
			FeedID:      entry.FeedID,
			Status:      entry.Status,
			Hash:        entry.Hash,
			Title:       entry.Title,
			URL:         entry.URL,
			CommentsURL: entry.CommentsURL,
			Date:        entry.Date,
			CreatedAt:   entry.CreatedAt,
			ChangedAt:   entry.ChangedAt,
			Content:     entry.Content,
			Author:      entry.Author,
			ShareCode:   entry.ShareCode,
			Starred:     entry.Starred,
			ReadingTime: entry.ReadingTime,
			Enclosures:  entry.Enclosures,
			Tags:        entry.Tags,
		})
	}

	return &WebhookNewEntriesEvent{
		EventType: NewEntriesEventType,
		Feed: &WebhookFeed{
			ID:         feed.ID,
			UserID:     feed.UserID,
			CategoryID: feed.Category.ID,
			Category:   &WebhookCategory{ID: feed.Category.ID, Title: feed.Category.Title},
			FeedURL:    feed.FeedURL,
			SiteURL:    feed.SiteURL,
			Title:      feed.Title,
			CheckedAt:  feed.CheckedAt,
		},
		Entries: webhookEntries,
	}
}

// NewSaveEntryEvent builds the wire event for a single manually saved entry.
func NewSaveEntryEvent(entry *model.Entry) *WebhookSaveEntryEvent {
	return &WebhookSaveEntryEvent{
		EventType: SaveEntryEventType,
		Entry: &WebhookEntry{
			ID:          entry.ID,
			UserID:      entry.UserID,
			FeedID:      entry.FeedID,
			Status:      entry.Status,
			Hash:        entry.Hash,
			Title:       entry.Title,
			URL:         entry.URL,
			CommentsURL: entry.CommentsURL,
			Date:        entry.Date,
			CreatedAt:   entry.CreatedAt,
			ChangedAt:   entry.ChangedAt,
			Content:     entry.Content,
			Author:      entry.Author,
			ShareCode:   entry.ShareCode,
			Starred:     entry.Starred,
			ReadingTime: entry.ReadingTime,
			Enclosures:  entry.Enclosures,
			Tags:        entry.Tags,
			Feed: &WebhookFeed{
				ID:         entry.Feed.ID,
				UserID:     entry.Feed.UserID,
				CategoryID: entry.Feed.Category.ID,
				Category:   &WebhookCategory{ID: entry.Feed.Category.ID, Title: entry.Feed.Category.Title},
				FeedURL:    entry.Feed.FeedURL,
				SiteURL:    entry.Feed.SiteURL,
				Title:      entry.Feed.Title,
				CheckedAt:  entry.Feed.CheckedAt,
			},
		},
	}
}

type WebhookFeed struct {
	ID         int64            `json:"id"`
	UserID     int64            `json:"user_id"`
	CategoryID int64            `json:"category_id"`
	Category   *WebhookCategory `json:"category,omitempty"`
	FeedURL    string           `json:"feed_url"`
	SiteURL    string           `json:"site_url"`
	Title      string           `json:"title"`
	CheckedAt  time.Time        `json:"checked_at"`
}

type WebhookCategory struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
}

type WebhookEntry struct {
	ID          int64               `json:"id"`
	UserID      int64               `json:"user_id"`
	FeedID      int64               `json:"feed_id"`
	Status      string              `json:"status"`
	Hash        string              `json:"hash"`
	Title       string              `json:"title"`
	URL         string              `json:"url"`
	CommentsURL string              `json:"comments_url"`
	Date        time.Time           `json:"published_at"`
	CreatedAt   time.Time           `json:"created_at"`
	ChangedAt   time.Time           `json:"changed_at"`
	Content     string              `json:"content"`
	Author      string              `json:"author"`
	ShareCode   string              `json:"share_code"`
	Starred     bool                `json:"starred"`
	ReadingTime int                 `json:"reading_time"`
	Enclosures  model.EnclosureList `json:"enclosures"`
	Tags        []string            `json:"tags"`
	Feed        *WebhookFeed        `json:"feed,omitempty"`
}

type WebhookNewEntriesEvent struct {
	EventType string          `json:"event_type"`
	Feed      *WebhookFeed    `json:"feed"`
	Entries   []*WebhookEntry `json:"entries"`
}

type WebhookSaveEntryEvent struct {
	EventType string        `json:"event_type"`
	Entry     *WebhookEntry `json:"entry"`
}
