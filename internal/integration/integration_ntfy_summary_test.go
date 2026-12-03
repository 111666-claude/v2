// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"miniflux.app/v2/internal/integration/ntfy"
	"miniflux.app/v2/internal/model"
)

// integrationFakeClock is the fake clock used by the end-to-end wiring test.
type integrationFakeClock struct {
	t time.Time
}

func (c *integrationFakeClock) Now() time.Time          { return c.t }
func (c *integrationFakeClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

// ntfyStubServer is an Ntfy HTTP stub that records every published payload and
// can fail the first failFirst requests with HTTP 500.
type ntfyStubServer struct {
	mu        sync.Mutex
	requests  int
	failFirst int
	statuses  []int
	bodies    [][]byte
}

func (s *ntfyStubServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)

	s.mu.Lock()
	s.requests++
	attempt := s.requests
	s.bodies = append(s.bodies, append([]byte(nil), body...))
	failing := attempt <= s.failFirst
	if failing {
		s.statuses = append(s.statuses, http.StatusInternalServerError)
	} else {
		s.statuses = append(s.statuses, http.StatusOK)
	}
	s.mu.Unlock()

	if failing {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *ntfyStubServer) snapshot() (int, []int, [][]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	statuses := append([]int(nil), s.statuses...)
	bodies := make([][]byte, len(s.bodies))
	for i, body := range s.bodies {
		bodies[i] = append([]byte(nil), body...)
	}
	return s.requests, statuses, bodies
}

func newNtfyStubServer(t *testing.T, failFirst int) (*ntfyStubServer, *httptest.Server) {
	t.Helper()
	stub := &ntfyStubServer{failFirst: failFirst}
	server := httptest.NewServer(stub)
	t.Cleanup(server.Close)
	return stub, server
}

// TestPushEntriesNtfySummaryEndToEnd drives PushEntries (the real refresh
// entry point) with summary mode enabled against an Ntfy HTTP stub that fails
// exactly once. It uses a fake-clock hub so window close and retry timing are
// deterministic, and verifies the number of HTTP notifications, the
// aggregated JSON content (total count, per-subscription grouping and openable
// links) and recovery after the failure.
func TestPushEntriesNtfySummaryEndToEnd(t *testing.T) {
	configureIntegrationAllowPrivateNetworksOption(t)

	clock := &integrationFakeClock{t: time.Date(2026, time.December, 4, 10, 0, 0, 0, time.UTC)}
	stub, server := newNtfyStubServer(t, 1)

	hub := ntfy.NewSummaryHub(ntfy.SummaryHubConfig{
		Now:                   clock.Now,
		DisableBackgroundLoop: true,
		Backoff:               func(int) time.Duration { return time.Minute },
		NewSender: func(userIntegrations *model.Integration, _ *model.Feed) ntfy.SummarySender {
			return ntfy.NewClient(
				userIntegrations.NtfyURL,
				userIntegrations.NtfyTopic,
				userIntegrations.NtfyAPIToken,
				userIntegrations.NtfyUsername,
				userIntegrations.NtfyPassword,
				userIntegrations.NtfyIconURL,
				userIntegrations.NtfyInternalLinks,
				0,
			)
		},
	})

	previousHub := ntfy.DefaultSummaryHub()
	ntfy.SetDefaultSummaryHub(hub)
	t.Cleanup(func() {
		ntfy.SetDefaultSummaryHub(previousHub)
		hub.Stop()
	})

	userIntegrations := &model.Integration{
		UserID:                   7,
		NtfyEnabled:              true,
		NtfySummaryEnabled:       true,
		NtfySummaryWindowMinutes: 10,
		NtfyURL:                  server.URL,
		NtfyTopic:                "e2e-summary-topic",
	}
	feedA := &model.Feed{ID: 1, Title: "Tech Daily", NtfyEnabled: true}
	feedB := &model.Feed{ID: 2, Title: "World News", NtfyEnabled: true}

	entriesA := model.Entries{
		{ID: 101, Title: "Go 1.27 released", URL: "https://tech.example.com/go-1-27"},
		{ID: 102, Title: "A new RSS reader", URL: "https://tech.example.com/rss-reader"},
		{ID: 103, Title: "Postgres 18 tips", URL: "https://tech.example.com/pg18-tips"},
	}
	entriesB := model.Entries{
		{ID: 201, Title: "City opens new library", URL: "https://news.example.com/library"},
		{ID: 202, Title: "Weather: cold weekend", URL: "https://news.example.com/weather"},
	}

	// Two subscriptions deliver new articles in one refresh burst.
	PushEntries(feedA, entriesA, userIntegrations)
	PushEntries(feedB, entriesB, userIntegrations)
	// Repeated fetches replay the same articles and must not be counted twice.
	PushEntries(feedA, entriesA, userIntegrations)
	PushEntries(feedB, entriesB, userIntegrations)

	if requests, _, _ := stub.snapshot(); requests != 0 {
		t.Fatalf("HTTP requests before window close = %d, want 0 (summary must be buffered)", requests)
	}

	// Window closes at 10:10; the first delivery hits the stub's one 500.
	clock.Advance(10 * time.Minute)
	hub.TickAll(context.Background())

	requests, statuses, _ := stub.snapshot()
	if requests != 1 {
		t.Fatalf("HTTP requests after window close = %d, want 1", requests)
	}
	if statuses[0] != http.StatusInternalServerError {
		t.Fatalf("first request status = %d, want 500 (failure stub)", statuses[0])
	}
	if got := hub.PendingCount(userIntegrations.UserID); got != 1 {
		t.Fatalf("pending summaries after failed send = %d, want 1 (retained)", got)
	}

	// Retry after the deterministic backoff; the stub now succeeds.
	clock.Advance(time.Minute)
	hub.TickAll(context.Background())

	requests, statuses, bodies := stub.snapshot()
	if requests != 2 {
		t.Fatalf("HTTP requests after retry = %d, want 2", requests)
	}
	if statuses[1] != http.StatusOK {
		t.Fatalf("retry request status = %d, want 200 (recovery)", statuses[1])
	}
	if got := hub.PendingCount(userIntegrations.UserID); got != 0 {
		t.Fatalf("pending summaries after recovery = %d, want 0", got)
	}

	// The successful retry carries the aggregated summary content.
	var summaryPayload map[string]any
	if err := json.Unmarshal(bodies[1], &summaryPayload); err != nil {
		t.Fatalf("unmarshal summary payload: %v", err)
	}
	if summaryPayload["topic"] != "e2e-summary-topic" {
		t.Errorf("summary topic = %v, want e2e-summary-topic", summaryPayload["topic"])
	}
	if summaryPayload["markdown"] != true {
		t.Errorf("summary payload should enable markdown, got %v", summaryPayload["markdown"])
	}
	title, _ := summaryPayload["title"].(string)
	message, _ := summaryPayload["message"].(string)
	if !strings.Contains(title, "5 篇新文章") || !strings.Contains(title, "2 个订阅") {
		t.Errorf("summary title must state total and subscription count, got %q", title)
	}
	for _, wanted := range []string{
		"Tech Daily", "World News",
		"Go 1.27 released", "A new RSS reader", "Postgres 18 tips",
		"City opens new library", "Weather: cold weekend",
		"https://tech.example.com/go-1-27",
		"https://tech.example.com/rss-reader",
		"https://tech.example.com/pg18-tips",
		"https://news.example.com/library",
		"https://news.example.com/weather",
	} {
		if !strings.Contains(message, wanted) {
			t.Errorf("summary message missing %q\nmessage:\n%s", wanted, message)
		}
	}

	// An article arriving after the window end goes into the next summary.
	PushEntries(feedA, model.Entries{{ID: 104, Title: "Fresh after window", URL: "https://tech.example.com/after-window"}}, userIntegrations)
	clock.Advance(10 * time.Minute)
	hub.TickAll(context.Background())

	requests, statuses, bodies = stub.snapshot()
	if requests != 3 {
		t.Fatalf("HTTP requests after second window = %d, want 3", requests)
	}
	if statuses[2] != http.StatusOK {
		t.Fatalf("second window request status = %d, want 200", statuses[2])
	}
	var secondPayload map[string]any
	if err := json.Unmarshal(bodies[2], &secondPayload); err != nil {
		t.Fatalf("unmarshal second summary payload: %v", err)
	}
	secondMessage, _ := secondPayload["message"].(string)
	if !strings.Contains(secondMessage, "Fresh after window") || !strings.Contains(secondMessage, "https://tech.example.com/after-window") {
		t.Errorf("second summary must contain the post-window article:\n%s", secondMessage)
	}
	if strings.Contains(secondMessage, "go-1-27") {
		t.Errorf("second summary must not contain articles from the first window:\n%s", secondMessage)
	}

	// Exactly two summary notifications were delivered successfully (the
	// first HTTP attempt was the injected failure and was retried).
	successes := 0
	for _, status := range statuses {
		if status == http.StatusOK {
			successes++
		}
	}
	if successes != 2 {
		t.Fatalf("successful Ntfy notifications = %d, want 2", successes)
	}
}

// TestPushEntriesNtfyPerEntryWhenSummaryDisabled verifies the legacy behavior
// is unchanged when the user-level summary switch is off: each new article is
// published as its own Ntfy message with the article URL as click target.
func TestPushEntriesNtfyPerEntryWhenSummaryDisabled(t *testing.T) {
	configureIntegrationAllowPrivateNetworksOption(t)

	stub, server := newNtfyStubServer(t, 0)

	userIntegrations := &model.Integration{
		UserID:             8,
		NtfyEnabled:        true,
		NtfySummaryEnabled: false,
		NtfyURL:            server.URL,
		NtfyTopic:          "per-entry-topic",
	}
	feed := &model.Feed{ID: 3, Title: "Per-entry Feed", NtfyEnabled: true, NtfyPriority: 2}
	entries := model.Entries{
		{ID: 301, Title: "First article", URL: "https://example.com/first"},
		{ID: 302, Title: "Second article", URL: "https://example.com/second"},
	}

	PushEntries(feed, entries, userIntegrations)

	requests, statuses, bodies := stub.snapshot()
	if requests != 2 {
		t.Fatalf("per-entry mode sent %d requests, want 2 (one per article)", requests)
	}
	for i, status := range statuses {
		if status != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i+1, status)
		}
		var payload map[string]any
		if err := json.Unmarshal(bodies[i], &payload); err != nil {
			t.Fatalf("unmarshal per-entry payload %d: %v", i+1, err)
		}
		if payload["topic"] != "per-entry-topic" {
			t.Errorf("payload %d topic = %v", i+1, payload["topic"])
		}
		if payload["title"] != "Per-entry Feed" {
			t.Errorf("payload %d title = %v, want feed title", i+1, payload["title"])
		}
		if _, hasMarkdown := payload["markdown"]; hasMarkdown {
			t.Errorf("per-entry payload %d must not enable summary markdown", i+1)
		}
		wantEntry := entries[i]
		if payload["message"] != wantEntry.Title {
			t.Errorf("payload %d message = %v, want %q", i+1, payload["message"], wantEntry.Title)
		}
		if payload["click"] != wantEntry.URL {
			t.Errorf("payload %d click = %v, want %q", i+1, payload["click"], wantEntry.URL)
		}
		if priority, _ := payload["priority"].(float64); int(priority) != 2 {
			t.Errorf("payload %d priority = %v, want feed priority 2", i+1, payload["priority"])
		}
	}
}
