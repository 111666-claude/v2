// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api // import "miniflux.app/v2/internal/api"

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

func newUnreadFeedTestEntries() model.Entries {
	published := time.Date(2025, time.January, 2, 10, 0, 0, 0, time.UTC)
	changed := published.Add(time.Hour)

	// Two entries backed by subscriptions that carry the same source GUID
	// (hence the same stored hash) but different primary keys and feeds.
	first := model.NewEntry()
	first.ID = 101
	first.UserID = 7
	first.FeedID = 11
	first.Hash = "shared-source-guid-digest"
	first.Title = "Shared GUID — subscription A"
	first.URL = "https://a.example/post/shared"
	first.Author = "Alice"
	first.Content = "<p>Content from subscription A.</p>"
	first.Date = published
	first.ChangedAt = changed
	first.Tags = []string{"news"}
	first.Feed.Title = "Feed A"
	first.Feed.FeedURL = "https://a.example/feed.xml"
	first.Feed.SiteURL = "https://a.example/"

	second := model.NewEntry()
	second.ID = 202
	second.UserID = 7
	second.FeedID = 22
	second.Hash = "shared-source-guid-digest"
	second.Title = "Shared GUID — subscription B"
	second.URL = "https://b.example/post/shared"
	second.Content = "<p>Content from subscription B.</p>"
	second.Date = published.Add(2 * time.Hour)
	second.ChangedAt = changed.Add(2 * time.Hour)
	second.Feed.Title = "Feed B"
	second.Feed.FeedURL = "https://b.example/feed.xml"

	return model.Entries{first, second}
}

func newUnreadFeedTestUser() *model.User {
	return &model.User{ID: 7, Username: "alice", Language: "en_US"}
}

func TestResolveUnreadFeedFormat(t *testing.T) {
	tests := []struct {
		name    string
		target  string
		accept  string
		forced  unreadFeedFormat
		want    unreadFeedFormat
		wantErr bool
	}{
		{name: "default is RSS", target: "/v1/unread/feed", want: unreadFeedFormatRSS},
		{name: "format query atom", target: "/v1/unread/feed?format=atom", want: unreadFeedFormatAtom},
		{name: "format query rss alias", target: "/v1/unread/feed?format=rss2", want: unreadFeedFormatRSS},
		{name: "invalid format", target: "/v1/unread/feed?format=json", wantErr: true},
		{name: "accept atom only", target: "/v1/unread/feed", accept: "application/atom+xml", want: unreadFeedFormatAtom},
		{name: "accept rss only", target: "/v1/unread/feed", accept: "application/rss+xml", want: unreadFeedFormatRSS},
		{name: "accept wildcard defaults rss", target: "/v1/unread/feed", accept: "*/*", want: unreadFeedFormatRSS},
		{name: "q values prefer rss", target: "/v1/unread/feed", accept: "application/atom+xml;q=0.8, application/rss+xml;q=1", want: unreadFeedFormatRSS},
		{name: "q values prefer atom", target: "/v1/unread/feed", accept: "application/rss+xml;q=0.5, application/atom+xml;q=0.9", want: unreadFeedFormatAtom},
		{name: "query beats accept", target: "/v1/unread/feed?format=rss", accept: "application/atom+xml", want: unreadFeedFormatRSS},
		{name: "forced atom alias wins", target: "/v1/unread/rss", accept: "application/rss+xml", forced: unreadFeedFormatAtom, want: unreadFeedFormatAtom},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", tc.target, nil)
			if tc.accept != "" {
				r.Header.Set("Accept", tc.accept)
			}

			got, err := resolveUnreadFeedFormat(r, tc.forced)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got format %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got format %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUnreadFeedCursorRoundTrip(t *testing.T) {
	original := unreadFeedCursor{
		PublishedAt: time.Date(2025, 1, 2, 10, 0, 0, 123456000, time.UTC),
		EntryID:     4242,
	}

	token := encodeUnreadFeedCursor(original)
	if token == "" || strings.ContainsAny(token, "+/=") {
		t.Fatalf("cursor must be unpadded base64url, got %q", token)
	}

	decoded, err := decodeUnreadFeedCursor(token)
	if err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if !decoded.PublishedAt.Equal(original.PublishedAt) || decoded.EntryID != original.EntryID {
		t.Fatalf("round trip mismatch: got %+v, want %+v", decoded, original)
	}

	for _, invalid := range []string{"", "not-a-cursor", "a.b.c", "0.1", "abc.-5", "////"} {
		if invalid == "" {
			continue
		}
		if _, err := decodeUnreadFeedCursor(invalid); err == nil {
			t.Fatalf("expected error for invalid cursor %q", invalid)
		}
	}
}

func TestRenderRSSUnreadFeed(t *testing.T) {
	entries := newUnreadFeedTestEntries()
	// The handler queries newest-first (published_at DESC, id DESC).
	ordered := model.Entries{entries[1], entries[0]}
	doc := unreadFeedDocument{
		format:    unreadFeedFormatRSS,
		user:      newUnreadFeedTestUser(),
		entries:   ordered,
		origin:    "http://127.0.0.1:8080",
		selfURL:   "http://127.0.0.1:8080/v1/unread/feed",
		nextURL:   "http://127.0.0.1:8080/v1/unread/feed?cursor=abc",
		updatedAt: ordered[0].ChangedAt,
	}

	body, contentType, err := renderUnreadFeed(doc)
	if err != nil {
		t.Fatalf("render failed: %v", err)
	}
	if contentType != rssContentType {
		t.Fatalf("unexpected content type %q", contentType)
	}
	text := string(body)
	if !strings.HasPrefix(text, xml.Header) {
		t.Fatalf("document must start with the XML header")
	}
	if !strings.Contains(text, `<rss version="2.0"`) {
		t.Fatalf("missing RSS root: %s", text)
	}

	// Use a dedicated parse shape without colon-prefixed struct tags:
	// encoding/xml does not map "atom:link" tags back onto namespaced
	// elements when unmarshaling, and such a field can shadow the plain
	// "link" field of the same struct. The rendered wire document itself is
	// valid (see the raw assertions below).
	var parsed struct {
		Channel struct {
			Title string `xml:"title"`
			Items []struct {
				Title string `xml:"title"`
				Link  string `xml:"link"`
				GUID  struct {
					Value       string `xml:",chardata"`
					IsPermaLink string `xml:"isPermaLink,attr"`
				} `xml:"guid"`
				Source *struct {
					Value string `xml:",chardata"`
					URL   string `xml:"url,attr"`
				} `xml:"source"`
				Categories []string `xml:"category"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("output is not valid XML: %v\n%s", err, text)
	}

	if parsed.Channel.Title != "Miniflux unread entries — alice" {
		t.Fatalf("unexpected channel title %q", parsed.Channel.Title)
	}
	// The channel <link> is asserted as raw text: the channel also contains
	// namespaced <atom:link> elements whose local name is "link", and Go's
	// encoding/xml maps a plain xml:"link" scalar to both.
	if !strings.Contains(text, "<link>http://127.0.0.1:8080/</link>") {
		t.Fatalf("missing channel link: %s", text)
	}
	if len(parsed.Channel.Items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(parsed.Channel.Items))
	}

	guids := make(map[string]int)
	for _, item := range parsed.Channel.Items {
		guids[item.GUID.Value]++
		if item.GUID.IsPermaLink != "false" {
			t.Fatalf("guid must be a non-permalink URN: %+v", item.GUID)
		}
	}
	if guids[unreadEntryGUID(entries[0])] != 1 || guids[unreadEntryGUID(entries[1])] != 1 {
		t.Fatalf("each entry must have its own stable GUID, got %v", guids)
	}
	if len(guids) != 2 {
		t.Fatalf("same source GUID across subscriptions must not collapse items: %v", guids)
	}

	firstItem := parsed.Channel.Items[0] // Newest first: second fixture entry is later.
	if firstItem.Title != entries[1].Title {
		t.Fatalf("ordering/title mismatch: %q", firstItem.Title)
	}
	if firstItem.Source == nil || firstItem.Source.URL != "https://b.example/feed.xml" || firstItem.Source.Value != "Feed B" {
		t.Fatalf("missing subscription source: %+v", firstItem.Source)
	}
	if len(firstItem.Categories) != 0 {
		t.Fatalf("second entry has no tags, got %v", firstItem.Categories)
	}

	firstWithTag := parsed.Channel.Items[1]
	if len(firstWithTag.Categories) != 1 || firstWithTag.Categories[0] != "news" {
		t.Fatalf("tag not rendered: %v", firstWithTag.Categories)
	}

	if !strings.Contains(text, `<atom:link rel="self" href="`+doc.selfURL+`"`) {
		t.Fatalf("missing self atom:link: %s", text)
	}
	if !strings.Contains(text, `<atom:link rel="next" href="`+doc.nextURL+`"`) {
		t.Fatalf("missing next atom:link: %s", text)
	}

	// HTML content must be escaped as XML text but remain present.
	if !strings.Contains(text, "&lt;p&gt;Content from subscription A.&lt;/p&gt;") {
		t.Fatalf("entry content was not XML-escaped: %s", text)
	}
}

func TestRenderAtomUnreadFeed(t *testing.T) {
	entries := newUnreadFeedTestEntries()
	doc := unreadFeedDocument{
		format:    unreadFeedFormatAtom,
		user:      newUnreadFeedTestUser(),
		entries:   entries,
		origin:    "http://127.0.0.1:8080",
		selfURL:   "http://127.0.0.1:8080/v1/unread/atom",
		updatedAt: entries[1].ChangedAt,
	}

	body, contentType, err := renderUnreadFeed(doc)
	if err != nil {
		t.Fatalf("render failed: %v", err)
	}
	if contentType != atomContentType {
		t.Fatalf("unexpected content type %q", contentType)
	}

	var parsed atomFeedDocument
	if err := xml.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("output is not valid Atom XML: %v\n%s", err, body)
	}
	if parsed.XMLName.Local != "feed" || parsed.Namespace != atomNamespace {
		t.Fatalf("unexpected Atom root: %+v", parsed.XMLName)
	}
	if parsed.ID != "urn:miniflux:unread-feed:7" {
		t.Fatalf("unexpected feed id %q", parsed.ID)
	}
	if parsed.Updated != entries[1].ChangedAt.UTC().Format(time.RFC3339) {
		t.Fatalf("unexpected feed updated %q", parsed.Updated)
	}
	if len(parsed.Entries) != 2 {
		t.Fatalf("expected 2 atom entries, got %d", len(parsed.Entries))
	}

	seenIDs := map[string]bool{}
	for _, entry := range parsed.Entries {
		seenIDs[entry.ID] = true
		if entry.Content == nil || entry.Content.Type != "html" {
			t.Fatalf("atom content must be html: %+v", entry.Content)
		}
		var alternate bool
		for _, link := range entry.Links {
			if link.Rel == "alternate" && link.Href != "" {
				alternate = true
			}
		}
		if !alternate {
			t.Fatalf("entry %q missing alternate link", entry.Title)
		}
	}
	if !seenIDs[unreadEntryGUID(entries[0])] || !seenIDs[unreadEntryGUID(entries[1])] {
		t.Fatalf("atom entry ids must match stable GUIDs: %v", seenIDs)
	}
}

func TestComputeUnreadFeedETag(t *testing.T) {
	entries := newUnreadFeedTestEntries()
	state := &storage.UnreadFeedState{Count: 2, LatestChangedAt: entries[1].ChangedAt}

	first := computeUnreadFeedETag(7, unreadFeedFormatRSS, 100, "", state, entries)
	second := computeUnreadFeedETag(7, unreadFeedFormatRSS, 100, "", state, entries)
	if first != second {
		t.Fatalf("ETag must be deterministic: %q vs %q", first, second)
	}
	if !strings.HasPrefix(first, `"`) || !strings.HasSuffix(first, `"`) {
		t.Fatalf("ETag must be a quoted strong validator: %q", first)
	}

	cases := map[string]string{
		"different user":          computeUnreadFeedETag(8, unreadFeedFormatRSS, 100, "", state, entries),
		"different format":        computeUnreadFeedETag(7, unreadFeedFormatAtom, 100, "", state, entries),
		"different limit":         computeUnreadFeedETag(7, unreadFeedFormatRSS, 25, "", state, entries),
		"different cursor":        computeUnreadFeedETag(7, unreadFeedFormatRSS, 100, "cursor-token", state, entries),
		"different count":         computeUnreadFeedETag(7, unreadFeedFormatRSS, 100, "", &storage.UnreadFeedState{Count: 3, LatestChangedAt: state.LatestChangedAt}, entries),
		"different latest change": computeUnreadFeedETag(7, unreadFeedFormatRSS, 100, "", &storage.UnreadFeedState{Count: 2, LatestChangedAt: state.LatestChangedAt.Add(time.Second)}, entries),
	}
	for name, other := range cases {
		if other == first {
			t.Fatalf("ETag must change when %s changes", name)
		}
	}

	// A status change (entry leaves the unread page) changes the fingerprint.
	readEntries := model.Entries{entries[1]}
	afterRead := computeUnreadFeedETag(7, unreadFeedFormatRSS, 100, "", &storage.UnreadFeedState{Count: 1, LatestChangedAt: entries[1].ChangedAt}, readEntries)
	if afterRead == first {
		t.Fatal("ETag must change after an entry is marked read")
	}
}

func TestUnreadFeedETagMatches(t *testing.T) {
	etag := `"abc123"`
	tests := []struct {
		name        string
		ifNoneMatch string
		wantMatch   bool
	}{
		{name: "absent", ifNoneMatch: "", wantMatch: false},
		{name: "exact", ifNoneMatch: `"abc123"`, wantMatch: true},
		{name: "weak client token", ifNoneMatch: `W/"abc123"`, wantMatch: true},
		{name: "list with match", ifNoneMatch: `"other", "abc123"`, wantMatch: true},
		{name: "star", ifNoneMatch: `*`, wantMatch: true},
		{name: "mismatch", ifNoneMatch: `"def456"`, wantMatch: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/v1/unread/feed", nil)
			if tc.ifNoneMatch != "" {
				r.Header.Set("If-None-Match", tc.ifNoneMatch)
			}
			if got := unreadFeedETagMatches(r, etag); got != tc.wantMatch {
				t.Fatalf("match=%v, want %v", got, tc.wantMatch)
			}
		})
	}
}

func TestUnreadFeedModifiedSince(t *testing.T) {
	lastModified := time.Date(2025, 1, 2, 10, 0, 30, 0, time.UTC)

	tests := []struct {
		name string
		ims  string
		want bool
	}{
		{name: "absent", ims: "", want: false},
		{name: "after modification", ims: time.Date(2025, 1, 2, 11, 0, 0, 0, time.UTC).Format(http.TimeFormat), want: true},
		{name: "before modification", ims: time.Date(2025, 1, 2, 9, 0, 0, 0, time.UTC).Format(http.TimeFormat), want: false},
		{name: "same second", ims: lastModified.Truncate(time.Second).Format(http.TimeFormat), want: true},
		{name: "invalid date", ims: "not-a-date", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/v1/unread/feed", nil)
			if tc.ims != "" {
				r.Header.Set("If-Modified-Since", tc.ims)
			}
			if got := unreadFeedModifiedSince(r, lastModified); got != tc.want {
				t.Fatalf("modifiedSince=%v, want %v", got, tc.want)
			}
		})
	}
}
