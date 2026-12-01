// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	miniflux "miniflux.app/v2/client"
	"miniflux.app/v2/internal/http/server/servertest"
)

// apiRawRequest sends an HTTP request to the in-process test server with the
// given headers and JSON body. A nil body sends no request body.
func apiRawRequest(t *testing.T, method, path string, headers http.Header, body any) (int, []byte) {
	t.Helper()

	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("Unable to encode request body: %v", err)
		}
		reader = bytes.NewReader(payload)
	}

	request, err := http.NewRequest(method, servertest.Require(t).URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	for key, values := range headers {
		request.Header[key] = values
	}

	return servertest.Send(t, request)
}

func apiKeyHeaders(token string) http.Header {
	return http.Header{"X-Auth-Token": []string{token}}
}

func basicAuthHeader(username, password string) http.Header {
	return http.Header{
		"Authorization": []string{"Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))},
	}
}

func mergeHeaders(headerSets ...http.Header) http.Header {
	merged := http.Header{}
	for _, headers := range headerSets {
		for key, values := range headers {
			merged[key] = append(merged[key], values...)
		}
	}
	return merged
}

func decodeAPIKeyResponse(t *testing.T, body []byte) *miniflux.APIKey {
	t.Helper()

	var apiKey miniflux.APIKey
	if err := json.Unmarshal(body, &apiKey); err != nil {
		t.Fatalf("Unable to decode API key response %q: %v", body, err)
	}
	return &apiKey
}

// createScopeTestFixture creates a regular user with a subscribed fixture feed
// containing three entries and returns the clients and IDs needed by the
// scope acceptance tests.
func createScopeTestFixture(t *testing.T) (*miniflux.Client, *miniflux.User, *servertest.FeedFixture, int64, miniflux.Entries) {
	t.Helper()

	ownerClient, owner := newRegularUser(t)
	fixture := servertest.NewFeedFixture(t)
	feedID := fixture.Subscribe(t, ownerClient)
	entries := servertest.FeedEntries(t, ownerClient, feedID)
	return ownerClient, owner, fixture, feedID, entries
}

// TestAPIKeyScopeCreationAndReadAccess verifies that scoped keys can be
// created through the real HTTP API, invalid scopes are rejected, scope
// spellings are canonicalized, and a read-only key can read subscriptions,
// categories and articles while keys created without a scope keep full access.
func TestAPIKeyScopeCreationAndReadAccess(t *testing.T) {
	t.Parallel()

	ownerClient, owner, _, feedID, entries := createScopeTestFixture(t)
	server := servertest.Require(t)
	entryID := entries[0].ID

	categories, err := ownerClient.Categories()
	if err != nil {
		t.Fatal(err)
	}
	if len(categories) == 0 {
		t.Fatal("Expected the user to have at least one category")
	}
	categoryID := categories[0].ID

	ownerHeaders := basicAuthHeader(owner.Username, regularUserPassword)

	// An unknown scope is an HTTP 400, enforced by the creation handler/validator
	// on the real route (not merely by the HTML form).
	status, body := apiRawRequest(t, http.MethodPost, "/v1/api-keys", ownerHeaders,
		map[string]string{"description": "Invalid scope key", "scope": "superadmin"},
	)
	if status != http.StatusBadRequest {
		t.Fatalf(`Invalid scope should be rejected with 400, got %d: %s`, status, body)
	}

	// Accepted scope spellings are normalized to the canonical stored value.
	for _, scope := range []string{miniflux.APIKeyScopeReadOnly, "read-only", "read_only", "RO"} {
		description := "Alias scope " + scope
		status, body = apiRawRequest(t, http.MethodPost, "/v1/api-keys", ownerHeaders,
			map[string]string{"description": description, "scope": scope},
		)
		if status != http.StatusCreated {
			t.Fatalf(`Creating a key with scope %q should succeed with 201, got %d: %s`, scope, status, body)
		}
		createdKey := decodeAPIKeyResponse(t, body)
		if createdKey.Scope != miniflux.APIKeyScopeReadOnly {
			t.Fatalf(`Scope %q should be canonicalized to %q, got %q`, scope, miniflux.APIKeyScopeReadOnly, createdKey.Scope)
		}
		if createdKey.Token == "" {
			t.Fatalf(`Created key must return its plaintext token once`)
		}

		// Every accepted read-only key can authenticate and read the account.
		aliasClient := miniflux.NewClient(server.URL, createdKey.Token)
		me, err := aliasClient.Me()
		if err != nil {
			t.Fatalf(`Read-only key with scope %q should authenticate: %v`, scope, err)
		}
		if me.ID != owner.ID {
			t.Fatalf(`Expected authenticated user %d, got %d`, owner.ID, me.ID)
		}
	}

	// A canonical read-only key used through the generated client.
	readOnlyKey, err := ownerClient.CreateAPIKeyWithScope("Acceptance Read-only Key", miniflux.APIKeyScopeReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	if readOnlyKey.Scope != miniflux.APIKeyScopeReadOnly {
		t.Fatalf(`Expected scope %q, got %q`, miniflux.APIKeyScopeReadOnly, readOnlyKey.Scope)
	}

	readOnlyClient := miniflux.NewClient(server.URL, readOnlyKey.Token)

	me, err := readOnlyClient.Me()
	if err != nil {
		t.Fatalf(`Read-only key should read /v1/me: %v`, err)
	}
	if me.ID != owner.ID {
		t.Fatalf(`Expected user %d, got %d`, owner.ID, me.ID)
	}

	// Read subscriptions, categories and articles through the client.
	readOnlyCategories, err := readOnlyClient.Categories()
	if err != nil {
		t.Fatalf(`Read-only key should list categories: %v`, err)
	}
	if len(readOnlyCategories) != len(categories) {
		t.Fatalf(`Expected %d categories, got %d`, len(categories), len(readOnlyCategories))
	}

	readOnlyFeeds, err := readOnlyClient.Feeds()
	if err != nil {
		t.Fatalf(`Read-only key should list feeds: %v`, err)
	}
	if len(readOnlyFeeds) != 1 || readOnlyFeeds[0].ID != feedID {
		t.Fatalf(`Expected the fixture feed %d, got %+v`, feedID, readOnlyFeeds)
	}

	feedEntries, err := readOnlyClient.FeedEntries(feedID, nil)
	if err != nil {
		t.Fatalf(`Read-only key should read feed entries: %v`, err)
	}
	if len(feedEntries.Entries) != servertest.EntryCount {
		t.Fatalf(`Expected %d entries, got %d`, servertest.EntryCount, len(feedEntries.Entries))
	}

	entry, err := readOnlyClient.Entry(entryID)
	if err != nil {
		t.Fatalf(`Read-only key should read an entry: %v`, err)
	}
	if entry.ID != entryID {
		t.Fatalf(`Expected entry %d, got %d`, entryID, entry.ID)
	}

	// Every read-only HTTP route used by reading clients must return 200.
	readRoutes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v1/version"},
		{http.MethodGet, "/v1/me"},
		{http.MethodGet, "/v1/categories"},
		{http.MethodGet, "/v1/feeds"},
		{http.MethodGet, "/v1/feeds/counters"},
		{http.MethodGet, "/v1/entries/ids"},
		{http.MethodGet, "/v1/entries?limit=10"},
		{http.MethodGet, fmt.Sprintf("/v1/entries/%d", entryID)},
		{http.MethodGet, fmt.Sprintf("/v1/feeds/%d", feedID)},
		{http.MethodGet, fmt.Sprintf("/v1/feeds/%d/entries", feedID)},
		{http.MethodGet, fmt.Sprintf("/v1/categories/%d/entries", categoryID)},
		{http.MethodGet, "/v1/integrations/status"},
	}
	for _, route := range readRoutes {
		status, responseBody := apiRawRequest(t, route.method, route.path, apiKeyHeaders(readOnlyKey.Token), nil)
		if status != http.StatusOK {
			t.Errorf(`Read-only key: %s %s expected 200, got %d: %s`, route.method, route.path, status, responseBody)
		}
	}

	// A key created through the legacy client call (no scope field) defaults
	// to full access and can mutate entry state: old keys stay compatible.
	legacyKey, err := ownerClient.CreateAPIKey("Legacy Unscoped Key")
	if err != nil {
		t.Fatal(err)
	}
	if legacyKey.Scope != miniflux.APIKeyScopeReadWrite {
		t.Fatalf(`An unscoped key must default to %q, got %q`, miniflux.APIKeyScopeReadWrite, legacyKey.Scope)
	}
	legacyClient := miniflux.NewClient(server.URL, legacyKey.Token)
	if err := legacyClient.UpdateEntries([]int64{entryID}, miniflux.EntryStatusRead); err != nil {
		t.Fatalf(`A legacy key must retain write access: %v`, err)
	}
	updatedEntry, err := ownerClient.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if updatedEntry.Status != miniflux.EntryStatusRead {
		t.Fatalf(`Legacy key should have marked entry %d as read, status is %q`, entryID, updatedEntry.Status)
	}
}

// TestReadOnlyAPIKeyBlocksMutatingRoutes drives every state-changing API route
// with a read-only key and asserts 403, then verifies the attempted operations
// had no effect.
func TestReadOnlyAPIKeyBlocksMutatingRoutes(t *testing.T) {
	t.Parallel()

	ownerClient, owner, _, feedID, entries := createScopeTestFixture(t)
	entryID := entries[0].ID

	categories, err := ownerClient.Categories()
	if err != nil {
		t.Fatal(err)
	}
	categoryID := categories[0].ID

	readOnlyKey, err := ownerClient.CreateAPIKeyWithScope("Blocked Read-only Key", miniflux.APIKeyScopeReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	readOnlyHeaders := apiKeyHeaders(readOnlyKey.Token)

	categoriesBefore, err := ownerClient.Categories()
	if err != nil {
		t.Fatal(err)
	}
	feedsBefore, err := ownerClient.Feeds()
	if err != nil {
		t.Fatal(err)
	}
	entryBefore, err := ownerClient.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if entryBefore.Status != miniflux.EntryStatusUnread || entryBefore.Starred {
		t.Fatalf(`Fixture entry should start unread and unstarred, got status=%q starred=%v`, entryBefore.Status, entryBefore.Starred)
	}

	// One case per guarded route. Paths use real IDs so a 403 proves the
	// request matched the actual route and the scope guard fired.
	mutations := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"create user", http.MethodPost, "/v1/users", map[string]string{"username": "scope_should_not_create_user", "password": "whatever"}},
		{"update user", http.MethodPut, fmt.Sprintf("/v1/users/%d", owner.ID), map[string]any{"username": owner.Username}},
		{"delete user", http.MethodDelete, fmt.Sprintf("/v1/users/%d", owner.ID), nil},
		{"mark user entries read", http.MethodPut, fmt.Sprintf("/v1/users/%d/mark-all-as-read", owner.ID), nil},
		{"create category", http.MethodPost, "/v1/categories", map[string]string{"title": "Read-only Forbidden Category"}},
		{"update category", http.MethodPut, fmt.Sprintf("/v1/categories/%d", categoryID), map[string]string{"title": "Renamed By Read-only"}},
		{"delete category", http.MethodDelete, fmt.Sprintf("/v1/categories/%d", categoryID), nil},
		{"mark category read", http.MethodPut, fmt.Sprintf("/v1/categories/%d/mark-all-as-read", categoryID), nil},
		{"refresh category", http.MethodPut, fmt.Sprintf("/v1/categories/%d/refresh", categoryID), nil},
		{"discover is read-only but feed creation is not", http.MethodPost, "/v1/feeds", map[string]string{"feed_url": "http://blocked.example/feed.xml"}},
		{"refresh all feeds", http.MethodPut, "/v1/feeds/refresh", nil},
		{"refresh feed", http.MethodPut, fmt.Sprintf("/v1/feeds/%d/refresh", feedID), nil},
		{"update feed", http.MethodPut, fmt.Sprintf("/v1/feeds/%d", feedID), map[string]string{"title": "Hijacked Feed"}},
		{"delete feed", http.MethodDelete, fmt.Sprintf("/v1/feeds/%d", feedID), nil},
		{"mark feed read", http.MethodPut, fmt.Sprintf("/v1/feeds/%d/mark-all-as-read", feedID), nil},
		{"import subscriptions", http.MethodPost, "/v1/import", nil},
		{"import feed entries", http.MethodPost, fmt.Sprintf("/v1/feeds/%d/entries/import", feedID), []any{}},
		{"batch update entry status", http.MethodPut, "/v1/entries", map[string]any{"entry_ids": []int64{entryID}, "status": "read"}},
		{"update entry", http.MethodPut, fmt.Sprintf("/v1/entries/%d", entryID), map[string]any{}},
		{"bookmark entry", http.MethodPut, fmt.Sprintf("/v1/entries/%d/bookmark", entryID), nil},
		{"star entry", http.MethodPut, fmt.Sprintf("/v1/entries/%d/star", entryID), nil},
		{"create share", http.MethodPost, fmt.Sprintf("/v1/entries/%d/share", entryID), nil},
		{"delete share", http.MethodDelete, fmt.Sprintf("/v1/entries/%d/share", entryID), nil},
		{"save entry", http.MethodPost, fmt.Sprintf("/v1/entries/%d/save", entryID), nil},
		{"flush history PUT", http.MethodPut, "/v1/flush-history", nil},
		{"flush history DELETE", http.MethodDelete, "/v1/flush-history", nil},
		{"update enclosure progression", http.MethodPut, "/v1/enclosures/1", map[string]int{"media_progression": 42}},
		{"create API key", http.MethodPost, "/v1/api-keys", map[string]string{"description": "Read-only cannot create keys", "scope": "readwrite"}},
		{"list API keys", http.MethodGet, "/v1/api-keys", nil},
		{"delete API key", http.MethodDelete, fmt.Sprintf("/v1/api-keys/%d", readOnlyKey.ID), nil},
	}

	for _, mutation := range mutations {
		t.Run(mutation.name, func(t *testing.T) {
			status, responseBody := apiRawRequest(t, mutation.method, mutation.path, readOnlyHeaders, mutation.body)
			if status != http.StatusForbidden {
				t.Fatalf(`Read-only key %s %s: expected 403 Forbidden, got %d: %s`,
					mutation.method, mutation.path, status, responseBody)
			}
		})
	}

	// None of the blocked operations may have changed the account.
	categoriesAfter, err := ownerClient.Categories()
	if err != nil {
		t.Fatal(err)
	}
	if len(categoriesAfter) != len(categoriesBefore) {
		t.Fatalf(`Blocked category creation/deletion changed categories: before=%d after=%d`, len(categoriesBefore), len(categoriesAfter))
	}
	for _, category := range categoriesAfter {
		if category.Title == "Read-only Forbidden Category" || category.Title == "Renamed By Read-only" {
			t.Fatalf(`A blocked category mutation was persisted: %+v`, category)
		}
	}

	feedsAfter, err := ownerClient.Feeds()
	if err != nil {
		t.Fatal(err)
	}
	if len(feedsAfter) != len(feedsBefore) {
		t.Fatalf(`Blocked feed creation/deletion changed feeds: before=%d after=%d`, len(feedsBefore), len(feedsAfter))
	}

	entryAfter, err := ownerClient.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if entryAfter.Status != miniflux.EntryStatusUnread || entryAfter.Starred {
		t.Fatalf(`Blocked entry mutations were persisted: status=%q starred=%v`, entryAfter.Status, entryAfter.Starred)
	}

	apiKeys, err := ownerClient.APIKeys()
	if err != nil {
		t.Fatal(err)
	}
	if len(apiKeys) != 1 || apiKeys[0].ID != readOnlyKey.ID {
		t.Fatalf(`Blocked key management changed the key set: %+v`, apiKeys)
	}

	// The key that the blocked DELETE targeted is still usable.
	stillWorks := miniflux.NewClient(servertest.Require(t).URL, readOnlyKey.Token)
	if _, err := stillWorks.Me(); err != nil {
		t.Fatalf(`The read-only key should still work after the blocked deletion: %v`, err)
	}
}

// TestAPIKeyScopeCoexistsWithBasicAuth covers requests carrying both an
// X-Auth-Token and Basic credentials. The presented key's scope must govern
// even when valid Basic credentials are also sent; Basic-only auth keeps full
// account access.
func TestAPIKeyScopeCoexistsWithBasicAuth(t *testing.T) {
	t.Parallel()

	ownerClient, owner, _, _, entries := createScopeTestFixture(t)
	entryID := entries[0].ID

	readOnlyKey, err := ownerClient.CreateAPIKeyWithScope("Coexistence Read-only", miniflux.APIKeyScopeReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	readWriteKey, err := ownerClient.CreateAPIKeyWithScope("Coexistence Read-write", miniflux.APIKeyScopeReadWrite)
	if err != nil {
		t.Fatal(err)
	}

	ownerBasic := basicAuthHeader(owner.Username, regularUserPassword)
	readOnlyWithBasic := mergeHeaders(apiKeyHeaders(readOnlyKey.Token), ownerBasic)
	readWriteWithBasic := mergeHeaders(apiKeyHeaders(readWriteKey.Token), ownerBasic)

	// Read with both credentials: the API key identity is used.
	status, body := apiRawRequest(t, http.MethodGet, "/v1/me", readOnlyWithBasic, nil)
	if status != http.StatusOK {
		t.Fatalf(`GET /v1/me with read-only key + Basic should succeed, got %d: %s`, status, body)
	}
	var user miniflux.User
	if err := json.Unmarshal(body, &user); err != nil {
		t.Fatalf(`Unable to decode /v1/me response: %v`, err)
	}
	if user.ID != owner.ID {
		t.Fatalf(`Expected the key owner %d, got %d`, owner.ID, user.ID)
	}

	// A read-only key combined with VALID Basic credentials must still be
	// denied the write: scope comes from the key authentication context.
	status, body = apiRawRequest(t, http.MethodPut, fmt.Sprintf("/v1/entries/%d/star", entryID), readOnlyWithBasic, nil)
	if status != http.StatusForbidden {
		t.Fatalf(`Read-only key + valid Basic should be denied the star operation, got %d: %s`, status, body)
	}
	entry, err := ownerClient.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if entry.Starred {
		t.Fatal(`The blocked star operation was persisted`)
	}

	// A full-access key combined with Basic may perform the write.
	status, body = apiRawRequest(t, http.MethodPut, fmt.Sprintf("/v1/entries/%d/star", entryID), readWriteWithBasic, nil)
	if status != http.StatusNoContent {
		t.Fatalf(`Read-write key + Basic should star the entry with 204, got %d: %s`, status, body)
	}
	entry, err = ownerClient.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	if !entry.Starred {
		t.Fatal(`The full-access key + Basic star operation should have persisted`)
	}

	// Basic Auth alone is full account access and can create a category.
	status, body = apiRawRequest(t, http.MethodPost, "/v1/categories", ownerBasic,
		map[string]string{"title": "Basic Auth Full Access Category"},
	)
	if status != http.StatusCreated {
		t.Fatalf(`Basic Auth alone should create a category with 201, got %d: %s`, status, body)
	}
	var createdCategory miniflux.Category
	if err := json.Unmarshal(body, &createdCategory); err != nil {
		t.Fatalf(`Unable to decode created category: %v`, err)
	}
	if createdCategory.Title != "Basic Auth Full Access Category" {
		t.Fatalf(`Unexpected category title %q`, createdCategory.Title)
	}

	// When a valid key is present, the Basic header is not validated at all:
	// a wrong password alongside the read-only key still allows reads.
	readOnlyWithBadBasic := mergeHeaders(apiKeyHeaders(readOnlyKey.Token), basicAuthHeader(owner.Username, "definitely-wrong-password"))
	status, body = apiRawRequest(t, http.MethodGet, "/v1/me", readOnlyWithBadBasic, nil)
	if status != http.StatusOK {
		t.Fatalf(`A valid key should take precedence over an unused Basic header, got %d: %s`, status, body)
	}

	// No credentials at all → 401.
	status, body = apiRawRequest(t, http.MethodGet, "/v1/me", http.Header{}, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf(`Unauthenticated request should get 401, got %d: %s`, status, body)
	}
}

// TestRevokedAPIKeyIsRejected verifies that deleting a key immediately stops
// its token from authenticating, for both reads and writes.
func TestRevokedAPIKeyIsRejected(t *testing.T) {
	t.Parallel()

	ownerClient, _ := newRegularUser(t)
	server := servertest.Require(t)

	revocableKey, err := ownerClient.CreateAPIKeyWithScope("Key To Revoke", miniflux.APIKeyScopeReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	revokedClient := miniflux.NewClient(server.URL, revocableKey.Token)
	if _, err := revokedClient.Me(); err != nil {
		t.Fatalf(`The new key should work before revocation: %v`, err)
	}

	if err := ownerClient.DeleteAPIKey(revocableKey.ID); err != nil {
		t.Fatalf(`Deleting the key should succeed: %v`, err)
	}

	// Revoked token: read endpoint rejects with 401.
	status, body := apiRawRequest(t, http.MethodGet, "/v1/me", apiKeyHeaders(revocableKey.Token), nil)
	if status != http.StatusUnauthorized {
		t.Fatalf(`A revoked key should get 401 on reads, got %d: %s`, status, body)
	}

	// Revoked token: mutating endpoint also rejects at authentication (401),
	// before any scope decision.
	status, body = apiRawRequest(t, http.MethodPut, "/v1/entries", apiKeyHeaders(revocableKey.Token),
		map[string]any{"entry_ids": []int64{1}, "status": "read"},
	)
	if status != http.StatusUnauthorized {
		t.Fatalf(`A revoked key should get 401 on writes, got %d: %s`, status, body)
	}

	// Revoking an already revoked key is a not-found error for the owner.
	if err := ownerClient.DeleteAPIKey(revocableKey.ID); !errors.Is(err, miniflux.ErrNotFound) {
		t.Fatalf(`Deleting a missing key should return ErrNotFound, got %v`, err)
	}
}

// TestReadOnlyAPIKeyCrossUserIsolation verifies that a read-only key of one
// user cannot read or affect another user's resources, and that key management
// remains scoped to the owning user.
func TestReadOnlyAPIKeyCrossUserIsolation(t *testing.T) {
	t.Parallel()

	clientA, userA := newRegularUser(t)
	clientB, userB := newRegularUser(t)
	server := servertest.Require(t)

	fixture := servertest.NewFeedFixture(t)
	feedA := fixture.Subscribe(t, clientA)
	entriesA := servertest.FeedEntries(t, clientA, feedA)
	feedB := fixture.Subscribe(t, clientB)
	entriesB := servertest.FeedEntries(t, clientB, feedB)

	keyA, err := clientA.CreateAPIKeyWithScope("User A Read-only", miniflux.APIKeyScopeReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	keyB, err := clientB.CreateAPIKeyWithScope("User B Read-only", miniflux.APIKeyScopeReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	headersA := apiKeyHeaders(keyA.Token)

	// A's key works on A's own account and data.
	clientAWithKey := miniflux.NewClient(server.URL, keyA.Token)
	meA, err := clientAWithKey.Me()
	if err != nil {
		t.Fatalf(`A's read-only key should authenticate: %v`, err)
	}
	if meA.ID != userA.ID {
		t.Fatalf(`Expected A (%d), got %d`, userA.ID, meA.ID)
	}
	if _, err := clientAWithKey.FeedEntries(feedA, nil); err != nil {
		t.Fatalf(`A's read-only key should read A's feed: %v`, err)
	}
	if len(entriesA) != servertest.EntryCount {
		t.Fatalf(`Fixture setup for A produced %d entries`, len(entriesA))
	}

	// Cross-user reads are rejected by the user-scoped queries:
	// - a foreign feed/entry lookup is 404;
	// - a foreign feed's entry list fails the feed-ownership check (400).
	crossUserReadPaths := []struct {
		path       string
		wantStatus int
	}{
		{fmt.Sprintf("/v1/feeds/%d", feedB), http.StatusNotFound},
		{fmt.Sprintf("/v1/entries/%d", entriesB[0].ID), http.StatusNotFound},
		{fmt.Sprintf("/v1/feeds/%d/entries", feedB), http.StatusBadRequest},
	}
	for _, route := range crossUserReadPaths {
		status, body := apiRawRequest(t, http.MethodGet, route.path, headersA, nil)
		if status != route.wantStatus {
			t.Errorf(`User A read-only key GET %s: expected %d for cross-user access, got %d: %s`,
				route.path, route.wantStatus, status, body)
		}
		if bytes.Contains(bytes.ToLower(body), []byte(servertest.SearchTerm)) {
			t.Errorf(`Cross-user response for %s leaked B's article content: %s`, route.path, body)
		}
	}

	// A's read-only key cannot mutate B's entry: the scope guard returns 403.
	status, body := apiRawRequest(t, http.MethodPut, "/v1/entries", headersA,
		map[string]any{"entry_ids": []int64{entriesB[0].ID}, "status": "read"},
	)
	if status != http.StatusForbidden {
		t.Fatalf(`A's read-only key mutating B's entry should get 403, got %d: %s`, status, body)
	}
	entryB, err := clientB.Entry(entriesB[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if entryB.Status != miniflux.EntryStatusUnread {
		t.Fatalf(`B's entry must remain unread after A's blocked attempt, got %q`, entryB.Status)
	}

	// A's read-only key cannot manage B's API key.
	status, body = apiRawRequest(t, http.MethodDelete, fmt.Sprintf("/v1/api-keys/%d", keyB.ID), headersA, nil)
	if status != http.StatusForbidden {
		t.Fatalf(`A's read-only key deleting B's key should get 403, got %d: %s`, status, body)
	}

	// A's full Basic credentials are also scoped to A: deleting B's key is 404.
	status, body = apiRawRequest(t, http.MethodDelete, fmt.Sprintf("/v1/api-keys/%d", keyB.ID),
		basicAuthHeader(userA.Username, regularUserPassword), nil)
	if status != http.StatusNotFound {
		t.Fatalf(`A's Basic auth deleting B's key should get 404, got %d: %s`, status, body)
	}

	// B's key still works, proving A could not revoke it.
	clientBWithKey := miniflux.NewClient(server.URL, keyB.Token)
	meB, err := clientBWithKey.Me()
	if err != nil {
		t.Fatalf(`B's key should still work after cross-user attempts: %v`, err)
	}
	if meB.ID != userB.ID {
		t.Fatalf(`Expected B (%d), got %d`, userB.ID, meB.ID)
	}
}
