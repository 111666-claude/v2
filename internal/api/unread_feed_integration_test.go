// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	miniflux "miniflux.app/v2/client"
	"miniflux.app/v2/internal/http/server/servertest"
)

// unreadFeedTestClient is the HTTP client used by the unread feed acceptance
// tests. The default transport transparently handles gzip, exactly like a
// normal RSS reader stack.
var unreadFeedTestClient = &http.Client{Timeout: 30 * time.Second}

// unreadFeedNextCursorPattern extracts the cursor from the rel="next"
// atom:link. Matching a generic cursor= pattern would also hit the rel="self"
// link, which echoes the cursor of the page currently being fetched.
var unreadFeedNextCursorPattern = regexp.MustCompile(`rel="next"[^>]*cursor=([A-Za-z0-9_-]+)`)

type unreadFixtureItem struct {
	GUID    string
	Title   string
	Link    string
	PubDate string
}

// newUnreadRSSFixture starts a local RSS server serving the given items and
// shuts it down when the test ends.
func newUnreadRSSFixture(t *testing.T, channelTitle string, items []unreadFixtureItem) *httptest.Server {
	t.Helper()

	var document strings.Builder
	document.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	fmt.Fprintf(&document, `<rss version="2.0"><channel><title>%s</title><link>https://fixture.example/</link><description>Unread feed test fixture</description>`, channelTitle)

	for index, item := range items {
		pubDate := item.PubDate
		if pubDate == "" {
			pubDate = time.Date(2025, time.January, 1+index%27, 12, 0, 0, 0, time.UTC).Format(time.RFC1123Z)
		}
		fmt.Fprintf(&document,
			`<item><guid isPermaLink="false">%s</guid><title>%s</title><link>%s</link><pubDate>%s</pubDate><description>Description of %s</description></item>`,
			item.GUID, item.Title, item.Link, pubDate, item.Title,
		)
	}
	document.WriteString(`</channel></rss>`)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, document.String())
	}))
	t.Cleanup(server.Close)

	return server
}

// unreadFeedDo performs a request against the in-process server and returns
// the status, response headers and body. The mutate hook applies authentication
// or conditional headers.
func unreadFeedDo(t *testing.T, path string, mutate func(*http.Request)) (int, http.Header, []byte) {
	t.Helper()

	request, err := http.NewRequest(http.MethodGet, servertest.Require(t).URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(request)
	}

	response, err := unreadFeedTestClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, response.Header, body
}

func withBasicAuth(user *miniflux.User) func(*http.Request) {
	token := base64.StdEncoding.EncodeToString([]byte(user.Username + ":" + regularUserPassword))
	return func(request *http.Request) {
		request.Header.Set("Authorization", "Basic "+token)
	}
}

func withAPIKey(token string) func(*http.Request) {
	return func(request *http.Request) {
		request.Header.Set("X-Auth-Token", token)
	}
}

// unreadRSSItems is the minimal RSS shape used by the acceptance tests. It
// intentionally avoids a channel-level <link> field because the fixture output
// also contains namespaced <atom:link> elements whose local name is "link".
type unreadRSSItems struct {
	Channel struct {
		Items []struct {
			Title string `xml:"title"`
			Link  string `xml:"link"`
			GUID  string `xml:"guid"`
		} `xml:"item"`
	} `xml:"channel"`
}

func parseUnreadRSS(t *testing.T, body []byte) unreadRSSItems {
	t.Helper()
	var parsed unreadRSSItems
	if err := xml.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("Unable to parse RSS response: %v\n%s", err, body)
	}
	return parsed
}

func unreadFeedGUIDs(parsed unreadRSSItems) []string {
	guids := make([]string, 0, len(parsed.Channel.Items))
	for _, item := range parsed.Channel.Items {
		guids = append(guids, item.GUID)
	}
	return guids
}

func waitForUnreadEntries(t *testing.T, client *miniflux.Client, want int) *miniflux.EntryResultSet {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)
	var result *miniflux.EntryResultSet
	for time.Now().Before(deadline) {
		var err error
		result, err = client.Entries(&miniflux.Filter{Status: miniflux.EntryStatusUnread, Limit: 1000})
		if err != nil {
			t.Fatal(err)
		}
		if result.Total == want {
			return result
		}
		time.Sleep(100 * time.Millisecond)
	}

	t.Fatalf("Timed out waiting for %d unread entries, last total %d", want, result.Total)
	return result
}

func createUnreadFixtureFeed(t *testing.T, client *miniflux.Client, fixture *httptest.Server) int64 {
	t.Helper()
	feedID, err := client.CreateFeed(&miniflux.FeedCreationRequest{FeedURL: fixture.URL})
	if err != nil {
		t.Fatalf("Unable to create feed from %s: %v", fixture.URL, err)
	}
	return feedID
}

func entryURN(entryID int64) string {
	return fmt.Sprintf("urn:miniflux:entry:%d", entryID)
}

func stringSet(values []string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, value := range values {
		set[value] = true
	}
	return set
}

// TestUnreadFeedAuthentication verifies that the endpoint uses the existing
// API credential chain: anonymous and invalid credentials are rejected, while
// both API keys and HTTP Basic credentials work.
func TestUnreadFeedAuthentication(t *testing.T) {
	client, user := newRegularUser(t)
	fixture := newUnreadRSSFixture(t, "Auth feed", []unreadFixtureItem{
		{GUID: "auth-only-guid", Title: "Auth only article", Link: "https://auth.example/1", PubDate: "Mon, 01 Jan 2025 10:00:00 +0000"},
	})
	createUnreadFixtureFeed(t, client, fixture)
	waitForUnreadEntries(t, client, 1)

	// No credentials at all.
	status, _, body := unreadFeedDo(t, "/v1/unread/feed", nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("Expected 401 without credentials, got %d: %s", status, body)
	}

	// A bogus API key.
	status, _, body = unreadFeedDo(t, "/v1/unread/feed", withAPIKey("not-a-real-api-key"))
	if status != http.StatusUnauthorized {
		t.Fatalf("Expected 401 for invalid API key, got %d: %s", status, body)
	}

	// HTTP Basic with the user's password.
	status, headers, body := unreadFeedDo(t, "/v1/unread/feed", withBasicAuth(user))
	if status != http.StatusOK {
		t.Fatalf("Expected 200 with Basic auth, got %d: %s", status, body)
	}
	if !strings.Contains(headers.Get("Content-Type"), "application/rss+xml") {
		t.Fatalf("Unexpected Content-Type %q", headers.Get("Content-Type"))
	}
	if !strings.Contains(string(body), "Auth only article") {
		t.Fatalf("Basic-authenticated feed missing fixture entry: %s", body)
	}

	// An existing API key (X-Auth-Token) authenticates the same endpoint.
	apiKey, err := client.CreateAPIKey("unread-feed-auth-test")
	if err != nil {
		t.Fatal(err)
	}
	if apiKey.Token == "" {
		t.Fatal("CreateAPIKey must return the plaintext token once")
	}
	status, _, body = unreadFeedDo(t, "/v1/unread/feed", withAPIKey(apiKey.Token))
	if status != http.StatusOK {
		t.Fatalf("Expected 200 with API key, got %d: %s", status, body)
	}
	if !strings.Contains(string(body), "Auth only article") {
		t.Fatalf("API-key-authenticated feed missing fixture entry: %s", body)
	}
}

// TestUnreadFeedTwoAccountsSameGUIDIsolation is the core acceptance scenario:
// two accounts each subscribe to feeds carrying the same source GUID, and one
// account even has two subscriptions with that GUID. The aggregated feed must
// return every row with a distinct stable GUID, must never leak another
// account's entries, and must emit per-user validators and private caching
// directives.
func TestUnreadFeedTwoAccountsSameGUIDIsolation(t *testing.T) {
	clientA, userA := newRegularUser(t)
	clientB, userB := newRegularUser(t)

	const sharedGUID = "shared-guid-454"

	fixtureA1 := newUnreadRSSFixture(t, "Account A subscription 1", []unreadFixtureItem{
		{GUID: sharedGUID, Title: "Shared GUID A1", Link: "https://a1.example/shared-454", PubDate: "Mon, 01 Jan 2025 10:00:00 +0000"},
		{GUID: "a1-unique-454", Title: "A1 unique article", Link: "https://a1.example/only-a1", PubDate: "Tue, 02 Jan 2025 10:00:00 +0000"},
	})
	fixtureA2 := newUnreadRSSFixture(t, "Account A subscription 2", []unreadFixtureItem{
		{GUID: sharedGUID, Title: "Shared GUID A2", Link: "https://a2.example/shared-454", PubDate: "Wed, 03 Jan 2025 10:00:00 +0000"},
		{GUID: "a2-unique-454", Title: "A2 unique article", Link: "https://a2.example/only-a2", PubDate: "Thu, 04 Jan 2025 10:00:00 +0000"},
	})
	fixtureB1 := newUnreadRSSFixture(t, "Account B subscription 1", []unreadFixtureItem{
		{GUID: sharedGUID, Title: "Shared GUID B", Link: "https://b.example/shared-454", PubDate: "Fri, 05 Jan 2025 10:00:00 +0000"},
		{GUID: "b-unique-454", Title: "B unique article", Link: "https://b.example/only-b", PubDate: "Sat, 06 Jan 2025 10:00:00 +0000"},
	})

	createUnreadFixtureFeed(t, clientA, fixtureA1)
	createUnreadFixtureFeed(t, clientA, fixtureA2)
	createUnreadFixtureFeed(t, clientB, fixtureB1)

	resultA := waitForUnreadEntries(t, clientA, 4)
	resultB := waitForUnreadEntries(t, clientB, 2)

	// The database rows behind the shared source GUID share the stored hash
	// but are distinct entries in distinct subscriptions.
	var sharedA []*miniflux.Entry
	for _, entry := range resultA.Entries {
		if strings.HasPrefix(entry.Title, "Shared GUID A") {
			sharedA = append(sharedA, entry)
		}
	}
	if len(sharedA) != 2 {
		t.Fatalf("Expected two Account A entries with the shared GUID, got %d", len(sharedA))
	}
	if sharedA[0].Hash == "" || sharedA[0].Hash != sharedA[1].Hash {
		t.Fatalf("Shared source GUID must produce the same stored hash: %q vs %q", sharedA[0].Hash, sharedA[1].Hash)
	}
	if sharedA[0].ID == sharedA[1].ID || sharedA[0].FeedID == sharedA[1].FeedID {
		t.Fatalf("Shared GUID entries must remain distinct rows/subscriptions: %+v / %+v", sharedA[0], sharedA[1])
	}
	for _, entry := range resultB.Entries {
		if strings.HasPrefix(entry.Title, "Shared GUID") && entry.Hash != sharedA[0].Hash {
			t.Fatalf("Account B shared-GUID entry should share the source hash")
		}
	}

	// Account A aggregate: all four of its entries, including both shared-GUID
	// subscriptions, with unique stable URN GUIDs.
	status, headers, bodyA := unreadFeedDo(t, "/v1/unread/feed", withBasicAuth(userA))
	if status != http.StatusOK {
		t.Fatalf("Account A feed returned %d: %s", status, bodyA)
	}
	parsedA := parseUnreadRSS(t, bodyA)
	if len(parsedA.Channel.Items) != 4 {
		t.Fatalf("Account A expected 4 items, got %d: %s", len(parsedA.Channel.Items), bodyA)
	}

	guidsA := unreadFeedGUIDs(parsedA)
	if len(stringSet(guidsA)) != 4 {
		t.Fatalf("Aggregate GUIDs must be unique even for shared source GUIDs: %v", guidsA)
	}
	for _, guid := range guidsA {
		if !strings.HasPrefix(guid, "urn:miniflux:entry:") {
			t.Fatalf("GUID must be a stable entry URN, got %q", guid)
		}
	}

	textA := string(bodyA)
	for _, expected := range []string{"Shared GUID A1", "Shared GUID A2", "A1 unique article", "A2 unique article"} {
		if !strings.Contains(textA, expected) {
			t.Errorf("Account A feed missing %q", expected)
		}
	}
	for _, forbidden := range []string{"Shared GUID B", "B unique article", "https://b.example/"} {
		if strings.Contains(textA, forbidden) {
			t.Errorf("Account A feed leaked Account B data %q", forbidden)
		}
	}
	if cacheControl := headers.Get("Cache-Control"); !strings.Contains(cacheControl, "private") {
		t.Errorf("Personalized feed must send Cache-Control: private, got %q", cacheControl)
	}
	etagA := headers.Get("ETag")
	if etagA == "" || !strings.HasPrefix(etagA, `"`) {
		t.Errorf("Account A feed must return a quoted ETag, got %q", etagA)
	}

	// Account B aggregate: only its own two entries.
	status, headersB, bodyB := unreadFeedDo(t, "/v1/unread/feed", withBasicAuth(userB))
	if status != http.StatusOK {
		t.Fatalf("Account B feed returned %d: %s", status, bodyB)
	}
	parsedB := parseUnreadRSS(t, bodyB)
	if len(parsedB.Channel.Items) != 2 {
		t.Fatalf("Account B expected 2 items, got %d", len(parsedB.Channel.Items))
	}
	textB := string(bodyB)
	for _, expected := range []string{"Shared GUID B", "B unique article"} {
		if !strings.Contains(textB, expected) {
			t.Errorf("Account B feed missing %q", expected)
		}
	}
	for _, forbidden := range []string{"Shared GUID A1", "Shared GUID A2", "A1 unique", "A2 unique"} {
		if strings.Contains(textB, forbidden) {
			t.Errorf("Account B feed leaked Account A data %q", forbidden)
		}
	}

	// Validators are per-user: the same URL yields different ETags.
	etagB := headersB.Get("ETag")
	if etagB == "" || etagA == etagB {
		t.Fatalf("ETags must differ between accounts: A=%q B=%q", etagA, etagB)
	}

	// Account A can also read the aggregate with an API key.
	apiKeyA, err := clientA.CreateAPIKey("isolation-test-key")
	if err != nil {
		t.Fatal(err)
	}
	status, _, bodyWithKey := unreadFeedDo(t, "/v1/unread/feed", withAPIKey(apiKeyA.Token))
	if status != http.StatusOK {
		t.Fatalf("API-key request failed with %d: %s", status, bodyWithKey)
	}
	if len(parseUnreadRSS(t, bodyWithKey).Channel.Items) != 4 {
		t.Fatal("API-key aggregate must contain all four Account A entries")
	}
}

// TestUnreadFeedConditionalRequests verifies ETag/If-None-Match 304 semantics,
// validator variation by format, content negotiation, format aliases and
// parameter validation.
func TestUnreadFeedConditionalRequests(t *testing.T) {
	client, user := newRegularUser(t)
	fixture := newUnreadRSSFixture(t, "Conditional feed", []unreadFixtureItem{
		{GUID: "cond-1", Title: "Conditional article one", Link: "https://cond.example/1", PubDate: "Mon, 01 Jan 2025 10:00:00 +0000"},
		{GUID: "cond-2", Title: "Conditional article two", Link: "https://cond.example/2", PubDate: "Tue, 02 Jan 2025 10:00:00 +0000"},
		{GUID: "cond-3", Title: "Conditional article three", Link: "https://cond.example/3", PubDate: "Wed, 03 Jan 2025 10:00:00 +0000"},
	})
	createUnreadFixtureFeed(t, client, fixture)
	waitForUnreadEntries(t, client, 3)

	// First request: 200 with a strong ETag.
	status, headers, body := unreadFeedDo(t, "/v1/unread/feed", withBasicAuth(user))
	if status != http.StatusOK {
		t.Fatalf("Initial request failed: %d %s", status, body)
	}
	etag := headers.Get("ETag")
	if etag == "" {
		t.Fatal("Expected an ETag on the initial response")
	}

	// Exact validator replay -> 304 with no body.
	status, headers304, body304 := unreadFeedDo(t, "/v1/unread/feed", func(request *http.Request) {
		withBasicAuth(user)(request)
		request.Header.Set("If-None-Match", etag)
	})
	if status != http.StatusNotModified {
		t.Fatalf("Expected 304 for matching ETag %q, got %d (body=%s)", etag, status, body304)
	}
	if len(body304) != 0 {
		t.Fatalf("304 response must have no body, got %d bytes", len(body304))
	}
	if headers304.Get("ETag") != etag {
		t.Fatalf("304 must echo the ETag: %q vs %q", headers304.Get("ETag"), etag)
	}
	if !strings.Contains(headers304.Get("Cache-Control"), "private") {
		t.Fatalf("304 Cache-Control must remain private: %q", headers304.Get("Cache-Control"))
	}

	// Wildcard validator -> 304 as well.
	status, _, _ = unreadFeedDo(t, "/v1/unread/feed", func(request *http.Request) {
		withBasicAuth(user)(request)
		request.Header.Set("If-None-Match", "*")
	})
	if status != http.StatusNotModified {
		t.Fatalf("Expected 304 for If-None-Match: *, got %d", status)
	}

	// A non-matching validator -> 200 with the current representation.
	status, _, body = unreadFeedDo(t, "/v1/unread/feed", func(request *http.Request) {
		withBasicAuth(user)(request)
		request.Header.Set("If-None-Match", `"stale-validator"`)
	})
	if status != http.StatusOK {
		t.Fatalf("Expected 200 for non-matching ETag, got %d", status)
	}
	if !strings.Contains(string(body), "Conditional article one") {
		t.Fatal("Stale validator must return the full feed")
	}

	// Atom representation has its own validator and supports 304 too.
	status, atomHeaders, atomBody := unreadFeedDo(t, "/v1/unread/feed?format=atom", withBasicAuth(user))
	if status != http.StatusOK {
		t.Fatalf("Atom request failed: %d %s", status, atomBody)
	}
	if !strings.Contains(atomHeaders.Get("Content-Type"), "application/atom+xml") {
		t.Fatalf("Unexpected Atom Content-Type %q", atomHeaders.Get("Content-Type"))
	}
	atomETag := atomHeaders.Get("ETag")
	if atomETag == "" || atomETag == etag {
		t.Fatalf("Atom ETag must exist and differ from RSS ETag: rss=%q atom=%q", etag, atomETag)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(atomBody)), `<?xml`) || !strings.Contains(string(atomBody), "<feed") {
		t.Fatalf("Atom response does not look like an Atom document: %.200s", atomBody)
	}
	status, _, atom304Body := unreadFeedDo(t, "/v1/unread/feed?format=atom", func(request *http.Request) {
		withBasicAuth(user)(request)
		request.Header.Set("If-None-Match", atomETag)
	})
	if status != http.StatusNotModified || len(atom304Body) != 0 {
		t.Fatalf("Expected Atom 304 with empty body, got %d (%d bytes)", status, len(atom304Body))
	}

	// Content negotiation via Accept.
	status, headers, body = unreadFeedDo(t, "/v1/unread/feed", func(request *http.Request) {
		withBasicAuth(user)(request)
		request.Header.Set("Accept", "application/atom+xml")
	})
	if status != http.StatusOK || !strings.Contains(headers.Get("Content-Type"), "application/atom+xml") {
		t.Fatalf("Accept negotiation should select Atom, got status=%d ct=%q body=%.100s", status, headers.Get("Content-Type"), body)
	}

	// Format aliases.
	for path, contentType := range map[string]string{
		"/v1/unread/rss":  "application/rss+xml",
		"/v1/unread/atom": "application/atom+xml",
	} {
		status, headers, body = unreadFeedDo(t, path, withBasicAuth(user))
		if status != http.StatusOK {
			t.Errorf("Alias %s returned %d: %s", path, status, body)
			continue
		}
		if !strings.Contains(headers.Get("Content-Type"), contentType) {
			t.Errorf("Alias %s Content-Type = %q, want containing %q", path, headers.Get("Content-Type"), contentType)
		}
	}

	// Invalid parameters are rejected with 400 rather than producing a feed.
	for _, path := range []string{
		"/v1/unread/feed?format=json",
		"/v1/unread/feed?cursor=not-a-valid-cursor!",
		"/v1/unread/feed?limit=0",
		"/v1/unread/feed?limit=100000",
		"/v1/unread/feed?feed_id=99999999",
	} {
		status, _, body := unreadFeedDo(t, path, withBasicAuth(user))
		if status != http.StatusBadRequest {
			t.Errorf("Path %s expected 400, got %d: %s", path, status, body)
		}
	}
}

// TestUnreadFeedDoesNotMarkRead proves that fetching the aggregation feed is a
// read-only operation: repeated conditional and unconditional requests leave
// every entry unread.
func TestUnreadFeedDoesNotMarkRead(t *testing.T) {
	client, user := newRegularUser(t)
	fixture := newUnreadRSSFixture(t, "Read-only feed", []unreadFixtureItem{
		{GUID: "ro-1", Title: "Read only one", Link: "https://ro.example/1", PubDate: "Mon, 01 Jan 2025 10:00:00 +0000"},
		{GUID: "ro-2", Title: "Read only two", Link: "https://ro.example/2", PubDate: "Tue, 02 Jan 2025 10:00:00 +0000"},
	})
	createUnreadFixtureFeed(t, client, fixture)
	waitForUnreadEntries(t, client, 2)

	before, err := client.EntryIDs(&miniflux.EntryIDsFilter{Status: miniflux.EntryStatusUnread, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(before.EntryIDs, func(i, j int) bool { return before.EntryIDs[i] < before.EntryIDs[j] })

	for range 3 {
		status, headers, body := unreadFeedDo(t, "/v1/unread/feed", withBasicAuth(user))
		if status != http.StatusOK {
			t.Fatalf("Feed fetch failed: %d %s", status, body)
		}
		etag := headers.Get("ETag")
		status, _, _ = unreadFeedDo(t, "/v1/unread/feed", func(request *http.Request) {
			withBasicAuth(user)(request)
			request.Header.Set("If-None-Match", etag)
		})
		if status != http.StatusNotModified {
			t.Fatalf("Expected 304 on revalidation, got %d", status)
		}
	}

	after, err := client.EntryIDs(&miniflux.EntryIDsFilter{Status: miniflux.EntryStatusUnread, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(after.EntryIDs, func(i, j int) bool { return after.EntryIDs[i] < after.EntryIDs[j] })
	if fmt.Sprint(before.EntryIDs) != fmt.Sprint(after.EntryIDs) {
		t.Fatalf("Fetching the feed changed unread entries: before=%v after=%v", before.EntryIDs, after.EntryIDs)
	}

	entries := waitForUnreadEntries(t, client, 2)
	for _, entry := range entries.Entries {
		if entry.Status != miniflux.EntryStatusUnread {
			t.Fatalf("Entry %d status = %q, want unread", entry.ID, entry.Status)
		}
	}
}

// TestUnreadFeedReflectsReadStateChanges verifies the post-read acceptance
// scenario: marking an entry read changes the validator and removes it from
// the feed; a stale conditional request must return the fresh representation
// (200), and marking it unread brings it back.
func TestUnreadFeedReflectsReadStateChanges(t *testing.T) {
	client, user := newRegularUser(t)
	fixture := newUnreadRSSFixture(t, "State change feed", []unreadFixtureItem{
		{GUID: "state-keep-1", Title: "Keep article one", Link: "https://state.example/1", PubDate: "Mon, 01 Jan 2025 10:00:00 +0000"},
		{GUID: "state-target", Title: "Read target article", Link: "https://state.example/target", PubDate: "Tue, 02 Jan 2025 10:00:00 +0000"},
		{GUID: "state-keep-2", Title: "Keep article two", Link: "https://state.example/2", PubDate: "Wed, 03 Jan 2025 10:00:00 +0000"},
	})
	createUnreadFixtureFeed(t, client, fixture)
	result := waitForUnreadEntries(t, client, 3)

	var targetID int64
	for _, entry := range result.Entries {
		if entry.Title == "Read target article" {
			targetID = entry.ID
		}
	}
	if targetID == 0 {
		t.Fatal("Target entry not found")
	}

	status, headers, body := unreadFeedDo(t, "/v1/unread/feed", withBasicAuth(user))
	if status != http.StatusOK {
		t.Fatalf("Initial feed failed: %d %s", status, body)
	}
	etagBefore := headers.Get("ETag")
	if !strings.Contains(string(body), "Read target article") {
		t.Fatal("Target should be present before marking read")
	}

	if err := client.UpdateEntries([]int64{targetID}, miniflux.EntryStatusRead); err != nil {
		t.Fatal(err)
	}

	// The old validator must not produce a 304 once the unread set changed.
	status, _, bodyAfterRead := unreadFeedDo(t, "/v1/unread/feed", func(request *http.Request) {
		withBasicAuth(user)(request)
		request.Header.Set("If-None-Match", etagBefore)
	})
	if status != http.StatusOK {
		t.Fatalf("After a read-state change the stale ETag must yield 200, got %d", status)
	}
	textAfterRead := string(bodyAfterRead)
	if strings.Contains(textAfterRead, "Read target article") || strings.Contains(textAfterRead, "state.example/target") {
		t.Fatalf("Read entry must disappear from the unread feed: %s", textAfterRead)
	}
	if !strings.Contains(textAfterRead, "Keep article one") || !strings.Contains(textAfterRead, "Keep article two") {
		t.Fatalf("Other unread entries must remain: %s", textAfterRead)
	}
	parsedAfterRead := parseUnreadRSS(t, bodyAfterRead)
	if len(parsedAfterRead.Channel.Items) != 2 {
		t.Fatalf("Expected 2 items after marking one read, got %d", len(parsedAfterRead.Channel.Items))
	}

	_, headersAfterRead, _ := unreadFeedDo(t, "/v1/unread/feed", withBasicAuth(user))
	etagAfterRead := headersAfterRead.Get("ETag")
	if etagAfterRead == etagBefore {
		t.Fatal("ETag must change after an entry is marked read")
	}

	// The new validator is stable again.
	status, _, _ = unreadFeedDo(t, "/v1/unread/feed", func(request *http.Request) {
		withBasicAuth(user)(request)
		request.Header.Set("If-None-Match", etagAfterRead)
	})
	if status != http.StatusNotModified {
		t.Fatalf("New ETag should yield 304, got %d", status)
	}

	stored, err := client.Entry(targetID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != miniflux.EntryStatusRead {
		t.Fatalf("Target entry status = %q, want read", stored.Status)
	}

	// Marking the entry unread again restores it to the aggregation.
	if err := client.UpdateEntries([]int64{targetID}, miniflux.EntryStatusUnread); err != nil {
		t.Fatal(err)
	}
	status, _, bodyReopened := unreadFeedDo(t, "/v1/unread/feed", func(request *http.Request) {
		withBasicAuth(user)(request)
		request.Header.Set("If-None-Match", etagAfterRead)
	})
	if status != http.StatusOK {
		t.Fatalf("Re-marking unread must change the representation (expect 200), got %d", status)
	}
	if !strings.Contains(string(bodyReopened), "Read target article") {
		t.Fatal("Target should reappear after being marked unread")
	}
}

// TestUnreadFeedRevokedAPIKey verifies that deleting an API key immediately
// revokes access through the endpoint: credentials are looked up per request
// and never cached.
func TestUnreadFeedRevokedAPIKey(t *testing.T) {
	client, user := newRegularUser(t)
	fixture := newUnreadRSSFixture(t, "Revocation feed", []unreadFixtureItem{
		{GUID: "revoked-1", Title: "Revocation article", Link: "https://revoke.example/1", PubDate: "Mon, 01 Jan 2025 10:00:00 +0000"},
	})
	createUnreadFixtureFeed(t, client, fixture)
	waitForUnreadEntries(t, client, 1)

	apiKey, err := client.CreateAPIKey("revoke-this-key")
	if err != nil {
		t.Fatal(err)
	}

	status, _, body := unreadFeedDo(t, "/v1/unread/feed", withAPIKey(apiKey.Token))
	if status != http.StatusOK || !strings.Contains(string(body), "Revocation article") {
		t.Fatalf("Key should work before revocation: status=%d body=%s", status, body)
	}

	if err := client.DeleteAPIKey(apiKey.ID); err != nil {
		t.Fatal(err)
	}

	status, _, body = unreadFeedDo(t, "/v1/unread/feed", withAPIKey(apiKey.Token))
	if status != http.StatusUnauthorized {
		t.Fatalf("Revoked API key must be rejected with 401, got %d: %s", status, body)
	}

	// The account's password credential is independent and still works.
	status, _, body = unreadFeedDo(t, "/v1/unread/feed", withBasicAuth(user))
	if status != http.StatusOK || !strings.Contains(string(body), "Revocation article") {
		t.Fatalf("Basic auth should still work after key revocation: status=%d body=%s", status, body)
	}
}

// TestUnreadFeedCursorPagination proves the keyset cursor walks the complete
// unread set without duplicates, including when entries are marked read while
// pages are being consumed and all publication timestamps are identical (the
// tiebreak that breaks naive time cursors).
func TestUnreadFeedCursorPagination(t *testing.T) {
	client, user := newRegularUser(t)

	const entryCount = 60
	items := make([]unreadFixtureItem, 0, entryCount)
	for index := range entryCount {
		items = append(items, unreadFixtureItem{
			GUID:    fmt.Sprintf("cursor-guid-%02d", index),
			Title:   fmt.Sprintf("Cursor article %02d", index),
			Link:    fmt.Sprintf("https://cursor.example/%02d", index),
			PubDate: "Wed, 01 Jan 2025 00:00:00 +0000", // Identical for every entry.
		})
	}
	fixture := newUnreadRSSFixture(t, "Cursor pagination feed", items)
	createUnreadFixtureFeed(t, client, fixture)
	result := waitForUnreadEntries(t, client, entryCount)

	expectedURNs := make(map[string]bool, entryCount)
	for _, entry := range result.Entries {
		expectedURNs[entryURN(entry.ID)] = true
	}

	walk := func(t *testing.T, pageSize int) []string {
		t.Helper()
		var collected []string
		cursor := ""
		for page := 0; page < 10; page++ {
			path := fmt.Sprintf("/v1/unread/feed?limit=%d", pageSize)
			if cursor != "" {
				path += "&cursor=" + cursor
			}

			status, body := func() (int, []byte) {
				status, _, body := unreadFeedDo(t, path, withBasicAuth(user))
				return status, body
			}()
			if status != http.StatusOK {
				t.Fatalf("Cursor page %d (%s) returned %d: %s", page, path, status, body)
			}

			parsed := parseUnreadRSS(t, body)
			collected = append(collected, unreadFeedGUIDs(parsed)...)

			matches := unreadFeedNextCursorPattern.FindSubmatch(body)
			if matches == nil {
				return collected
			}
			cursor = string(matches[1])
		}
		t.Fatal("Cursor chain did not terminate")
		return nil
	}

	// Clean walk with 25 per page: 25 + 25 + 10, all 60 stable GUIDs exactly.
	clean := walk(t, 25)
	if len(clean) != entryCount {
		t.Fatalf("Clean walk collected %d items, want %d", len(clean), entryCount)
	}
	if len(stringSet(clean)) != entryCount {
		t.Fatalf("Clean walk produced duplicate GUIDs: %v", clean)
	}
	cleanSet := stringSet(clean)
	for urn := range expectedURNs {
		if !cleanSet[urn] {
			t.Errorf("Clean cursor walk missed entry %s", urn)
		}
	}

	// Now mutate the unread set mid-pagination: mark three entries that sit in
	// the older pages as read, then walk again with 20 per page. The collected
	// GUID set must equal the CURRENT unread set exactly (no misses, no dupes).
	ordered, err := client.Entries(&miniflux.Filter{
		Status:    miniflux.EntryStatusUnread,
		Limit:     1000,
		Order:     "id",
		Direction: "desc",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ordered.Entries) != entryCount {
		t.Fatalf("Expected %d entries ordered by id desc, got %d", entryCount, len(ordered.Entries))
	}
	midPageIDs := []int64{ordered.Entries[20].ID, ordered.Entries[25].ID, ordered.Entries[30].ID}
	if err := client.UpdateEntries(midPageIDs, miniflux.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	midPageURNs := map[string]bool{}
	for _, id := range midPageIDs {
		midPageURNs[entryURN(id)] = true
	}

	mutated := walk(t, 20)
	if len(mutated) != entryCount-3 {
		t.Fatalf("Mutated walk collected %d items, want %d", len(mutated), entryCount-3)
	}
	mutatedSet := stringSet(mutated)
	if len(mutatedSet) != entryCount-3 {
		t.Fatalf("Mutated walk produced duplicates: %d unique of %d", len(mutatedSet), len(mutated))
	}

	current, err := client.EntryIDs(&miniflux.EntryIDsFilter{Status: miniflux.EntryStatusUnread, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	currentURNs := map[string]bool{}
	for _, id := range current.EntryIDs {
		currentURNs[entryURN(id)] = true
	}
	if len(currentURNs) != entryCount-3 {
		t.Fatalf("Expected %d current unread, got %d", entryCount-3, len(currentURNs))
	}
	for urn := range currentURNs {
		if !mutatedSet[urn] {
			t.Errorf("Cursor walk missed currently-unread entry %s", urn)
		}
	}
	for urn := range mutatedSet {
		if !currentURNs[urn] {
			t.Errorf("Cursor walk returned stale/read entry %s", urn)
		}
		if midPageURNs[urn] {
			t.Errorf("Marked-read entry %s must not be returned", urn)
		}
	}
}
