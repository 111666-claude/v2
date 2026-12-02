// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	miniflux "miniflux.app/v2/client"
	"miniflux.app/v2/internal/clock"
	"miniflux.app/v2/internal/http/server/servertest"
)

// shareEntry posts to the share endpoint with an optional raw JSON body and
// returns the decoded response (nil on error statuses) and the status code.
func shareEntry(t *testing.T, testConfig *integrationTestConfig, user *miniflux.User, entryID int64, body string) (*miniflux.ShareCodeResponse, int) {
	t.Helper()

	path := "/v1/entries/" + strconv.FormatInt(entryID, 10) + "/share"
	response := testConfig.request(t, user, http.MethodPost, path, body)
	defer response.Body.Close()

	if response.StatusCode >= 400 {
		return nil, response.StatusCode
	}

	var shareResponse miniflux.ShareCodeResponse
	if err := json.NewDecoder(response.Body).Decode(&shareResponse); err != nil {
		t.Fatalf("Unable to decode the share response: %v", err)
	}
	return &shareResponse, response.StatusCode
}

func TestShareEntryWithExpirationEndpoint(t *testing.T) {
	t.Parallel()

	testConfig := requireIntegrationTestConfig(t)
	fixture := servertest.NewFeedFixture(t)
	regularUserClient, regularUser := testConfig.newRegularUser(t)
	feedID := fixture.Subscribe(t, regularUserClient)
	entryID := listFeedEntries(t, regularUserClient, feedID, &miniflux.Filter{Limit: 1}).Entries[0].ID

	// The API validates the expiration format and rejects past dates.
	for _, body := range []string{
		`{"expires_at": "not-a-date"}`,
		`{"expires_at": "2020-01-01T00:00:00Z"}`,
	} {
		if _, status := shareEntry(t, testConfig, regularUser, entryID, body); status != http.StatusBadRequest {
			t.Fatalf("Expected a bad request for %s, got status %d", body, status)
		}
	}

	// Nothing must have been shared by the rejected requests.
	entry, err := regularUserClient.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if entry.ShareCode != "" {
		t.Fatalf("Expected no share code after rejected requests, got %q", entry.ShareCode)
	}

	expiresAt := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	body, err := json.Marshal(map[string]string{"expires_at": expiresAt.Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}

	shareResponse, status := shareEntry(t, testConfig, regularUser, entryID, string(body))
	if status != http.StatusCreated {
		t.Fatalf("Expected status %d, got %d", http.StatusCreated, status)
	}
	if shareResponse.ShareCode == "" {
		t.Fatal("Expected a share code")
	}
	if shareResponse.ShareExpiresAt == nil || !shareResponse.ShareExpiresAt.Equal(expiresAt) {
		t.Fatalf("Expected expiration %v, got %v", expiresAt, shareResponse.ShareExpiresAt)
	}

	// The entry exposes its expiration through the API.
	entry, err = regularUserClient.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if entry.ShareExpiresAt == nil || !entry.ShareExpiresAt.Equal(expiresAt) {
		t.Fatalf("Expected the entry expiration to be %v, got %v", expiresAt, entry.ShareExpiresAt)
	}

	// Sharing again without a body keeps the existing code and expiration.
	shareResponse, status = shareEntry(t, testConfig, regularUser, entryID, "")
	if status != http.StatusOK {
		t.Fatalf("Expected status %d, got %d", http.StatusOK, status)
	}
	if shareResponse.ShareExpiresAt == nil || !shareResponse.ShareExpiresAt.Equal(expiresAt) {
		t.Fatalf("Expected the expiration to be kept, got %v", shareResponse.ShareExpiresAt)
	}

	// Unsharing clears the expiration too.
	if err := regularUserClient.UnshareEntry(entryID); err != nil {
		t.Fatal(err)
	}
	entry, err = regularUserClient.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if entry.ShareCode != "" || entry.ShareExpiresAt != nil {
		t.Fatalf("Expected the share code and expiration to be cleared, got %q / %v", entry.ShareCode, entry.ShareExpiresAt)
	}
}

func TestShareEntryEndpointRejectsFarFutureExpiration(t *testing.T) {
	t.Parallel()

	testConfig := requireIntegrationTestConfig(t)
	fixture := servertest.NewFeedFixture(t)
	regularUserClient, regularUser := testConfig.newRegularUser(t)
	feedID := fixture.Subscribe(t, regularUserClient)
	entryID := listFeedEntries(t, regularUserClient, feedID, &miniflux.Filter{Limit: 1}).Entries[0].ID

	if _, status := shareEntry(t, testConfig, regularUser, entryID, `{"expires_at": "294277-01-01T00:00:00Z"}`); status != http.StatusBadRequest {
		t.Fatalf("Expected a bad request for an out-of-range expiration, got status %d", status)
	}
}

func TestSharedEntryPageHonorsExpiration(t *testing.T) {
	// This test installs a fixed clock on the shared store for the duration of
	// the test, so it must not overlap with parallel tests that share entries.
	testConfig := requireIntegrationTestConfig(t)
	fixture := servertest.NewFeedFixture(t)
	regularUserClient, regularUser := testConfig.newRegularUser(t)
	feedID := fixture.Subscribe(t, regularUserClient)
	entryID := listFeedEntries(t, regularUserClient, feedID, &miniflux.Filter{Limit: 1}).Entries[0].ID

	now := time.Date(2026, time.December, 2, 12, 0, 0, 0, time.UTC)
	fixedClock := clock.NewFixed(now)
	testConfig.store.SetClock(fixedClock)
	t.Cleanup(func() { testConfig.store.SetClock(clock.System{}) })

	expiresAt := now.Add(time.Hour)
	shareResponse, status := shareEntry(t, testConfig, regularUser, entryID,
		`{"expires_at": "`+expiresAt.Format(time.RFC3339)+`"}`)
	if status != http.StatusCreated {
		t.Fatalf("Expected status %d, got %d", http.StatusCreated, status)
	}

	sharePath := testConfig.testBaseURL + "/share/" + shareResponse.ShareCode
	for _, moment := range []struct {
		name   string
		time   time.Time
		status int
	}{
		{"before expiration", expiresAt.Add(-time.Second), http.StatusOK},
		{"at expiration", expiresAt, http.StatusNotFound},
		{"after expiration", expiresAt.Add(time.Hour), http.StatusNotFound},
	} {
		t.Run(moment.name, func(t *testing.T) {
			fixedClock.Set(moment.time)
			if got := sharePageStatus(t, sharePath); got != moment.status {
				t.Fatalf("Expected status %d, got %d", moment.status, got)
			}
		})
	}

	// Sharing again after expiration creates a new code and keeps the old one dead.
	fixedClock.Set(expiresAt.Add(time.Minute))
	newShareResponse, status := shareEntry(t, testConfig, regularUser, entryID, "")
	if status != http.StatusCreated {
		t.Fatalf("Expected status %d after expiration, got %d", http.StatusCreated, status)
	}
	if newShareResponse.ShareCode == shareResponse.ShareCode {
		t.Fatal("Expected a new share code after expiration, got the expired one")
	}
	if got := sharePageStatus(t, sharePath); got != http.StatusNotFound {
		t.Fatalf("Expected the expired share page to remain not found, got %d", got)
	}
	if got := sharePageStatus(t, testConfig.testBaseURL+"/share/"+newShareResponse.ShareCode); got != http.StatusOK {
		t.Fatalf("Expected the new share page to be available, got %d", got)
	}
}

// sharePageStatus returns the status code of an anonymous request to the URL.
func sharePageStatus(t *testing.T, url string) int {
	t.Helper()

	response, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	return response.StatusCode
}

func TestShareEntryWithExpirationClient(t *testing.T) {
	t.Parallel()

	testConfig := requireIntegrationTestConfig(t)
	fixture := servertest.NewFeedFixture(t)
	regularUserClient, _ := testConfig.newRegularUser(t)
	feedID := fixture.Subscribe(t, regularUserClient)
	entryID := listFeedEntries(t, regularUserClient, feedID, &miniflux.Filter{Limit: 1}).Entries[0].ID

	expiresAt := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
	shareResponse, err := regularUserClient.ShareEntryWithExpiration(entryID, expiresAt)
	if err != nil {
		t.Fatal(err)
	}
	if shareResponse.ShareExpiresAt == nil || !shareResponse.ShareExpiresAt.Equal(expiresAt) {
		t.Fatalf("Expected expiration %v, got %v", expiresAt, shareResponse.ShareExpiresAt)
	}

	// The string-only method keeps returning the same code.
	shareCode, err := regularUserClient.ShareEntry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if shareCode != shareResponse.ShareCode {
		t.Fatalf("Expected the same share code, got %q and %q", shareCode, shareResponse.ShareCode)
	}
}
