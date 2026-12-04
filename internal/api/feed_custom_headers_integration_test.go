// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	miniflux "miniflux.app/v2/client"
)

// headerHit records one HTTP request received by the dual-host fixture.
type headerHit struct {
	host  string
	path  string
	token string
}

type dualHostFixture struct {
	origin *httptest.Server
	target *httptest.Server

	mu   sync.Mutex
	hits []headerHit
}

func newDualHostHeaderFixture(t *testing.T, tokenName string) *dualHostFixture {
	t.Helper()

	fixture := &dualHostFixture{}

	record := func(r *http.Request) {
		hit := headerHit{host: r.Host, path: r.URL.Path, token: r.Header.Get(tokenName)}
		fixture.mu.Lock()
		fixture.hits = append(fixture.hits, hit)
		fixture.mu.Unlock()
	}

	feedDocument := func(title, link string) string {
		return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
<channel>
	<title>%s</title>
	<link>%s</link>
	<description>Dual host custom header fixture</description>
	<item>
		<guid>entry-1</guid>
		<title>Fixture entry</title>
		<link>%s/entry-1</link>
		<description>Hello</description>
	</item>
</channel>
</rss>`, title, link, link)
	}

	targetMux := http.NewServeMux()
	targetMux.HandleFunc("GET /feed.xml", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, feedDocument("Foreign Site Feed", "http://"+r.Host))
	})
	targetMux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!DOCTYPE html><html><head><title>Foreign</title></head><body>Foreign site</body></html>`)
	})
	fixture.target = httptest.NewServer(targetMux)
	t.Cleanup(fixture.target.Close)

	originMux := http.NewServeMux()
	originMux.HandleFunc("GET /feed.xml", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, feedDocument("Origin Site Feed", "http://"+r.Host))
	})
	originMux.HandleFunc("GET /redirect", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		http.Redirect(w, r, fixture.target.URL+"/feed.xml", http.StatusFound)
	})
	originMux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!DOCTYPE html><html><head><title>Origin</title></head><body>Origin site</body></html>`)
	})
	fixture.origin = httptest.NewServer(originMux)
	t.Cleanup(fixture.origin.Close)

	return fixture
}

// tokensForPath returns the recorded X-Service-Token values for every request
// whose URL path matches, in chronological order.
func (f *dualHostFixture) tokensForPath(path string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	var tokens []string
	for _, hit := range f.hits {
		if hit.path == path {
			tokens = append(tokens, hit.token)
		}
	}
	return tokens
}

// hitsForHost returns recorded requests received by the given test server.
func (f *dualHostFixture) hitsForHost(server *httptest.Server) []headerHit {
	host := server.Listener.Addr().String()
	f.mu.Lock()
	defer f.mu.Unlock()

	var result []headerHit
	for _, hit := range f.hits {
		if hit.host == host {
			result = append(result, hit)
		}
	}
	return result
}

func (c *integrationTestConfig) authenticatedGet(t *testing.T, path, username, password string) any {
	t.Helper()

	req, err := http.NewRequest(http.MethodGet, c.testBaseURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(username, password)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s returned status %d", path, resp.StatusCode)
	}

	var body any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body
}

// TestFeedCustomHeadersAcceptance drives the full Miniflux stack (HTTP API,
// storage, feed handler, fetcher) against two local HTTP servers, covering
// the acceptance contract:
//
//   - the origin receives the configured X-Service-Token on subscribe/refresh;
//   - a redirect to a different local host does not carry the header;
//   - updating the header makes the next refresh use the new value;
//   - the secret value never appears in API responses.
func TestFeedCustomHeadersAcceptance(t *testing.T) {
	testConfig := requireIntegrationTestConfig(t)
	client, user := testConfig.newRegularUser(t)

	category, err := client.CreateCategory("Custom Headers Category")
	if err != nil {
		t.Fatal(err)
	}

	fixture := newDualHostHeaderFixture(t, "X-Service-Token")

	// 1. Subscribe to the direct origin feed with the first token value.
	feedID, err := client.CreateFeed(&miniflux.FeedCreationRequest{
		FeedURL:       fixture.origin.URL + "/feed.xml",
		CategoryID:    category.ID,
		CustomHeaders: []miniflux.CustomHeader{{Name: "X-Service-Token", Value: "token-v1"}},
	})
	if err != nil {
		t.Fatalf("CreateFeed with custom headers failed: %v", err)
	}
	if feedID == 0 {
		t.Fatal("Expected a non-zero feed ID")
	}

	originFeedTokens := fixture.tokensForPath("/feed.xml")
	if len(originFeedTokens) == 0 || originFeedTokens[0] != "token-v1" {
		t.Fatalf("Expected origin /feed.xml to receive token-v1, got %v", originFeedTokens)
	}

	// 2. The API response (single feed and list) must mask the value.
	feed, err := client.Feed(feedID)
	if err != nil {
		t.Fatalf("Feed failed: %v", err)
	}
	if len(feed.CustomHeaders) != 1 || feed.CustomHeaders[0].Name != "X-Service-Token" {
		t.Fatalf("Expected one custom header named X-Service-Token, got %#v", feed.CustomHeaders)
	}
	if feed.CustomHeaders[0].Value != miniflux.MaskedHeaderValue {
		t.Errorf("Expected masked value %q, got %q", miniflux.MaskedHeaderValue, feed.CustomHeaders[0].Value)
	}

	feedBody := testConfig.authenticatedGet(t, "/v1/feeds/"+strconv.FormatInt(feedID, 10), user.Username, testConfig.testRegularPassword)
	rawFeedBody, _ := json.Marshal(feedBody)
	if strings.Contains(string(rawFeedBody), "token-v1") {
		t.Fatalf("Feed detail API response leaked the custom header value: %s", rawFeedBody)
	}

	listBody := testConfig.authenticatedGet(t, "/v1/feeds", user.Username, testConfig.testRegularPassword)
	rawListBody, _ := json.Marshal(listBody)
	if strings.Contains(string(rawListBody), "token-v1") {
		t.Fatalf("Feed list API response leaked the custom header value: %s", rawListBody)
	}

	// 3. A feed whose origin redirects to the second local host: the origin
	// gets the header, the redirect target's feed request does not.
	redirectFeedID, err := client.CreateFeed(&miniflux.FeedCreationRequest{
		FeedURL:       fixture.origin.URL + "/redirect",
		CategoryID:    category.ID,
		CustomHeaders: []miniflux.CustomHeader{{Name: "X-Service-Token", Value: "token-v1"}},
	})
	if err != nil {
		t.Fatalf("CreateFeed with redirect failed: %v", err)
	}
	if redirectFeedID == 0 {
		t.Fatal("Expected a non-zero redirect feed ID")
	}

	redirectTokens := fixture.tokensForPath("/redirect")
	if len(redirectTokens) == 0 || redirectTokens[0] != "token-v1" {
		t.Errorf("Expected origin /redirect to receive token-v1, got %v", redirectTokens)
	}

	for _, hit := range fixture.hitsForHost(fixture.target) {
		if hit.path == "/feed.xml" && hit.token != "" {
			t.Errorf("Cross-host redirect target /feed.xml must not receive X-Service-Token, got %#v", hit)
		}
	}
	var sawEmptyTargetFeedHop bool
	for _, hit := range fixture.hitsForHost(fixture.target) {
		if hit.path == "/feed.xml" && hit.token == "" {
			sawEmptyTargetFeedHop = true
		}
	}
	if !sawEmptyTargetFeedHop {
		t.Fatal("Expected the redirect target to serve /feed.xml without the custom header")
	}

	// 4. Rotate the header value and refresh: the next origin fetch must use
	// the new value.
	newValue := "token-v2-rotated"
	updated, err := client.UpdateFeed(feedID, &miniflux.FeedModificationRequest{
		CustomHeaders: &[]miniflux.CustomHeader{{Name: "X-Service-Token", Value: newValue}},
	})
	if err != nil {
		t.Fatalf("UpdateFeed with new headers failed: %v", err)
	}
	if len(updated.CustomHeaders) != 1 || updated.CustomHeaders[0].Value != miniflux.MaskedHeaderValue {
		t.Fatalf("Updated feed response should mask the new value, got %#v", updated.CustomHeaders)
	}

	if err := client.RefreshFeed(feedID); err != nil {
		t.Fatalf("RefreshFeed failed: %v", err)
	}

	originFeedTokensAfter := fixture.tokensForPath("/feed.xml")
	var sawNewValue bool
	for _, token := range originFeedTokensAfter {
		if token == newValue {
			sawNewValue = true
		}
	}
	if !sawNewValue {
		t.Fatalf("Expected a later origin /feed.xml request with %q, all tokens: %v", newValue, originFeedTokensAfter)
	}
	// The last recorded origin feed fetch must carry the rotated value.
	last := originFeedTokensAfter[len(originFeedTokensAfter)-1]
	if last != newValue {
		t.Errorf("Expected the most recent /feed.xml token to be %q, got %q (all: %v)", newValue, last, originFeedTokensAfter)
	}

	// 5. The "headers" JSON alias is accepted by the discovery endpoint and
	// applied to the discovery fetch.
	aliasPayload, err := json.Marshal(map[string]any{
		"url":     fixture.origin.URL + "/feed.xml",
		"headers": []map[string]string{{"name": "X-Service-Token", "value": "alias-discover-token"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	aliasReq, err := http.NewRequest(http.MethodPost, testConfig.testBaseURL+"/v1/discover", bytes.NewReader(aliasPayload))
	if err != nil {
		t.Fatal(err)
	}
	aliasReq.Header.Set("Content-Type", "application/json")
	aliasReq.SetBasicAuth(user.Username, testConfig.testRegularPassword)
	aliasResp, err := http.DefaultClient.Do(aliasReq)
	if err != nil {
		t.Fatalf("Alias discover request failed: %v", err)
	}
	defer aliasResp.Body.Close()
	if aliasResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(aliasResp.Body)
		t.Fatalf("Alias discover returned %d: %s", aliasResp.StatusCode, body)
	}

	var discovered []map[string]any
	if err := json.NewDecoder(aliasResp.Body).Decode(&discovered); err != nil {
		t.Fatalf("Decode discover response: %v", err)
	}
	if len(discovered) == 0 {
		t.Fatal("Expected discovery to return at least one subscription")
	}

	var sawAliasToken bool
	for _, token := range fixture.tokensForPath("/feed.xml") {
		if token == "alias-discover-token" {
			sawAliasToken = true
		}
	}
	if !sawAliasToken {
		t.Errorf("Discovery with the 'headers' alias did not send the alias header; tokens: %v", fixture.tokensForPath("/feed.xml"))
	}
}
