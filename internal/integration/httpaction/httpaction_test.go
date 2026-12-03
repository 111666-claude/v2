// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package httpaction

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/model"
)

func allowPrivateNetworks(t *testing.T) {
	t.Helper()

	t.Setenv("INTEGRATION_ALLOW_PRIVATE_NETWORKS", "1")

	configParser := config.NewConfigParser()
	parsedOptions, err := configParser.ParseEnvironmentVariables()
	if err != nil {
		t.Fatalf("Unable to configure test options: %v", err)
	}

	previousOptions := config.Opts
	config.Opts = parsedOptions
	t.Cleanup(func() {
		config.Opts = previousOptions
	})
}

func captureAuditLog(t *testing.T) *bytes.Buffer {
	t.Helper()

	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() {
		slog.SetDefault(previous)
	})
	return &buf
}

type recordedRequest struct {
	Method         string
	Query          string
	Body           string
	IdempotencyKey string
	ContentType    string
}

type requestRecorder struct {
	mu       sync.Mutex
	requests []recordedRequest
}

func (r *requestRecorder) handler(statusCode int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.requests = append(r.requests, recordedRequest{
			Method:         req.Method,
			Query:          req.URL.RawQuery,
			Body:           string(body),
			IdempotencyKey: req.Header.Get("Idempotency-Key"),
			ContentType:    req.Header.Get("Content-Type"),
		})
		r.mu.Unlock()
		w.WriteHeader(statusCode)
	})
}

func (r *requestRecorder) all() []recordedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedRequest(nil), r.requests...)
}

func testEntry() *model.Entry {
	return &model.Entry{
		ID:      42,
		UserID:  7,
		Title:   "Example",
		URL:     "https://example.org/article",
		Author:  "Jane",
		Date:    time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Tags:    []string{"news"},
		Content: "full entry content that must not be sent",
	}
}

func TestSendEntryDeniesCrossUserEntry(t *testing.T) {
	allowPrivateNetworks(t)
	auditBuf := captureAuditLog(t)

	recorder := &requestRecorder{}
	server := httptest.NewServer(recorder.handler(http.StatusOK))
	defer server.Close()

	entry := testEntry()
	entry.UserID = 99

	client := NewClient(server.URL, MethodPost, PayloadJSON)
	err := client.SendEntry(entry, 7)
	if !errors.Is(err, ErrCrossUserEntry) {
		t.Fatalf("expected ErrCrossUserEntry, got %v", err)
	}

	if got := len(recorder.all()); got != 0 {
		t.Fatalf("expected no HTTP request for a cross-user entry, got %d", got)
	}

	out := auditBuf.String()
	if !strings.Contains(out, "cross_user_denial") {
		t.Fatalf("expected a cross_user_denial audit record, got: %s", out)
	}
	if !strings.Contains(out, `"entry_owner_user_id":99`) {
		t.Fatalf("expected the entry owner in the audit record, got: %s", out)
	}
}

func TestSendEntryPostJSONDigest(t *testing.T) {
	allowPrivateNetworks(t)
	auditBuf := captureAuditLog(t)

	recorder := &requestRecorder{}
	server := httptest.NewServer(recorder.handler(http.StatusOK))
	defer server.Close()

	client := NewClient(server.URL, MethodPost, PayloadJSON)
	if err := client.SendEntry(testEntry(), 7); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	requests := recorder.all()
	if len(requests) != 1 {
		t.Fatalf("expected 1 request, got %d", len(requests))
	}

	req := requests[0]
	if req.Method != http.MethodPost {
		t.Fatalf("expected POST, got %s", req.Method)
	}
	if req.ContentType != "application/json" {
		t.Fatalf("expected a JSON content type, got %q", req.ContentType)
	}
	if req.IdempotencyKey == "" {
		t.Fatal("expected an Idempotency-Key header")
	}

	var digest EntryDigest
	if err := json.Unmarshal([]byte(req.Body), &digest); err != nil {
		t.Fatalf("unable to decode the request body: %v", err)
	}
	if digest.EntryID != 42 || digest.Title != "Example" || digest.URL != "https://example.org/article" {
		t.Fatalf("unexpected digest: %+v", digest)
	}
	if strings.Contains(req.Body, "full entry content") {
		t.Fatalf("the digest must not contain the entry content: %s", req.Body)
	}

	out := auditBuf.String()
	if !strings.Contains(out, "delivery_attempt") || !strings.Contains(out, `"status_code":200`) {
		t.Fatalf("expected a delivery audit record with the status code, got: %s", out)
	}
	if !strings.Contains(out, `"request_payload"`) {
		t.Fatalf("expected the request payload in the audit record, got: %s", out)
	}
}

func TestSendEntryGetEntryID(t *testing.T) {
	allowPrivateNetworks(t)

	recorder := &requestRecorder{}
	server := httptest.NewServer(recorder.handler(http.StatusOK))
	defer server.Close()

	client := NewClient(server.URL, MethodGet, PayloadEntryID)
	if err := client.SendEntry(testEntry(), 7); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	requests := recorder.all()
	if len(requests) != 1 {
		t.Fatalf("expected 1 request, got %d", len(requests))
	}
	if requests[0].Method != http.MethodGet {
		t.Fatalf("expected GET, got %s", requests[0].Method)
	}
	if requests[0].Query != "entry_id=42" {
		t.Fatalf("expected the entry ID query parameter, got %q", requests[0].Query)
	}
	if requests[0].Body != "" {
		t.Fatalf("expected an empty body for GET, got %q", requests[0].Body)
	}
}

func TestSendEntryGetLink(t *testing.T) {
	allowPrivateNetworks(t)

	recorder := &requestRecorder{}
	server := httptest.NewServer(recorder.handler(http.StatusOK))
	defer server.Close()

	client := NewClient(server.URL, MethodGet, PayloadLink)
	if err := client.SendEntry(testEntry(), 7); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	requests := recorder.all()
	if len(requests) != 1 {
		t.Fatalf("expected 1 request, got %d", len(requests))
	}
	if requests[0].Query != "url=https%3A%2F%2Fexample.org%2Farticle" {
		t.Fatalf("expected the entry URL query parameter, got %q", requests[0].Query)
	}
}

func TestSendEntryPostEntryID(t *testing.T) {
	allowPrivateNetworks(t)

	recorder := &requestRecorder{}
	server := httptest.NewServer(recorder.handler(http.StatusOK))
	defer server.Close()

	client := NewClient(server.URL, MethodPost, PayloadEntryID)
	if err := client.SendEntry(testEntry(), 7); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	requests := recorder.all()
	if len(requests) != 1 {
		t.Fatalf("expected 1 request, got %d", len(requests))
	}
	if requests[0].Body != `{"entry_id":42}` {
		t.Fatalf("unexpected request body: %s", requests[0].Body)
	}
}

func TestSendEntryRetriesWithSameIdempotencyKey(t *testing.T) {
	allowPrivateNetworks(t)
	auditBuf := captureAuditLog(t)

	recorder := &requestRecorder{}
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			recorder.handler(http.StatusInternalServerError).ServeHTTP(w, r)
			return
		}
		recorder.handler(http.StatusOK).ServeHTTP(w, r)
	}))
	defer server.Close()

	client := NewClient(server.URL, MethodPost, PayloadJSON)
	if err := client.SendEntry(testEntry(), 7); err != nil {
		t.Fatalf("expected no error after retry, got %v", err)
	}

	requests := recorder.all()
	if len(requests) != 2 {
		t.Fatalf("expected 2 attempts, got %d", len(requests))
	}
	if requests[0].IdempotencyKey == "" || requests[0].IdempotencyKey != requests[1].IdempotencyKey {
		t.Fatalf("expected the same idempotency key on both attempts, got %q and %q",
			requests[0].IdempotencyKey, requests[1].IdempotencyKey)
	}

	out := auditBuf.String()
	if !strings.Contains(out, `"attempt":1`) || !strings.Contains(out, `"attempt":2`) {
		t.Fatalf("expected both attempts in the audit log, got: %s", out)
	}
}

func TestSendEntryDoesNotRetryOnClientError(t *testing.T) {
	allowPrivateNetworks(t)

	recorder := &requestRecorder{}
	server := httptest.NewServer(recorder.handler(http.StatusBadRequest))
	defer server.Close()

	client := NewClient(server.URL, MethodPost, PayloadJSON)
	err := client.SendEntry(testEntry(), 7)
	if err == nil {
		t.Fatal("expected an error for a 400 response")
	}
	if !strings.Contains(err.Error(), "400") {
		t.Fatalf("expected the status code in the error, got %v", err)
	}

	if got := len(recorder.all()); got != 1 {
		t.Fatalf("expected no retry on a 400 response, got %d requests", got)
	}
}

func TestSendEntryRejectsInvalidEndpoints(t *testing.T) {
	for _, endpoint := range []string{
		"ftp://example.org/hook",
		"https://user:password@example.org/hook",
		"example.org/no-scheme",
	} {
		client := NewClient(endpoint, MethodPost, PayloadJSON)
		if err := client.SendEntry(testEntry(), 7); err == nil {
			t.Fatalf("expected an error for endpoint %q", endpoint)
		}
	}
}

func TestSendEntryBlocksPrivateNetworksByDefault(t *testing.T) {
	// Private networks are blocked unless INTEGRATION_ALLOW_PRIVATE_NETWORKS
	// is set; the test server listens on 127.0.0.1.
	recorder := &requestRecorder{}
	server := httptest.NewServer(recorder.handler(http.StatusOK))
	defer server.Close()

	client := NewClient(server.URL, MethodPost, PayloadJSON)
	if err := client.SendEntry(testEntry(), 7); err == nil {
		t.Fatal("expected the request to a private address to be blocked")
	}

	if got := len(recorder.all()); got != 0 {
		t.Fatalf("expected no request to reach the private server, got %d", got)
	}
}

func TestSendEntryRejectsRedirectToNonHTTPScheme(t *testing.T) {
	allowPrivateNetworks(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "ftp://example.org/hook", http.StatusFound)
	}))
	defer server.Close()

	client := NewClient(server.URL, MethodPost, PayloadJSON)
	if err := client.SendEntry(testEntry(), 7); err == nil {
		t.Fatal("expected the redirect to a non-HTTP scheme to be rejected")
	}
}

func TestSendEntryFollowsRedirectToAllowedEndpoint(t *testing.T) {
	allowPrivateNetworks(t)

	recorder := &requestRecorder{}
	target := httptest.NewServer(recorder.handler(http.StatusOK))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/delivered", http.StatusFound)
	}))
	defer redirector.Close()

	client := NewClient(redirector.URL, MethodPost, PayloadEntryID)
	if err := client.SendEntry(testEntry(), 7); err != nil {
		t.Fatalf("expected the redirect to be followed, got %v", err)
	}

	if got := len(recorder.all()); got != 1 {
		t.Fatalf("expected 1 request on the redirect target, got %d", got)
	}
}
