// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package subscription_test

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/reader/fetcher"
	"miniflux.app/v2/internal/reader/parser"
	"miniflux.app/v2/internal/reader/subscription"
)

// The fixture documents below are small but complete so the same parser used at
// subscription creation accepts them.

const candFixtureAtomFeed = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
	<title>Fixture Atom Feed</title>
	<link href="http://fixture.example/atom"/>
	<id>http://fixture.example/atom</id>
	<updated>2026-01-01T00:00:00Z</updated>
	<entry>
		<title>Atom Entry One</title>
		<id>atom-entry-1</id>
		<updated>2026-01-01T00:00:00Z</updated>
		<summary>Hello from the fixture Atom feed.</summary>
	</entry>
</feed>`

const candFixtureRealAtomFeed = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
	<title>Redirected Real Atom Feed</title>
	<link href="http://fixture.example/real-atom"/>
	<id>http://fixture.example/real-atom</id>
	<updated>2026-02-02T00:00:00Z</updated>
	<entry>
		<title>Real Atom Entry</title>
		<id>real-atom-entry-1</id>
		<updated>2026-02-02T00:00:00Z</updated>
		<summary>This feed is reached after a redirect.</summary>
	</entry>
</feed>`

const candFixtureRSSFeed = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
	<channel>
		<title>Fixture RSS Feed</title>
		<link>http://fixture.example/rss</link>
		<description>A valid RSS fixture.</description>
		<item>
			<title>RSS Entry One</title>
			<link>http://fixture.example/rss/1</link>
			<guid>rss-entry-1</guid>
			<pubDate>Thu, 01 Jan 2026 00:00:00 GMT</pubDate>
			<description>Hello from the fixture RSS feed.</description>
		</item>
	</channel>
</rss>`

const candFixtureJSONFeed = `{
	"version": "https://jsonfeed.org/version/1.1",
	"title": "Fixture JSON Feed",
	"home_page_url": "http://fixture.example/",
	"feed_url": "http://fixture.example/feed.json",
	"items": [
		{
			"id": "json-entry-1",
			"title": "JSON Entry One",
			"url": "http://fixture.example/json/1",
			"content_html": "<p>Hello from the fixture JSON Feed.</p>"
		}
	]
}`

// candFixtureSoft404Page is the reported failure mode: the server answers 200
// with an HTML "404 Not Found" page for /atom.xml.
const candFixtureSoft404Page = `<!DOCTYPE html>
<html lang="en">
<head>
	<meta charset="utf-8">
	<title>404 Not Found</title>
</head>
<body>
	<h1>404 Not Found</h1>
	<p>Sorry, the page <code>/atom.xml</code> you requested could not be found on this server.</p>
</body>
</html>`

const candFixtureLoginPage = `<!DOCTYPE html>
<html lang="en">
<head>
	<meta charset="utf-8">
	<title>Sign in</title>
</head>
<body>
	<h1>Sign in</h1>
	<form method="post" action="/login">
		<label>Username <input type="text" name="username" autocomplete="username"></label>
		<label>Password <input type="password" name="password" autocomplete="current-password"></label>
		<button type="submit">Sign in</button>
	</form>
</body>
</html>`

// candFixtureTruncatedAtom is a feed document cut off in the middle of an
// entry: its root element is present so root-element sniffing alone accepts
// it, but a full parse fails with unexpected EOF.
const candFixtureTruncatedAtom = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
	<title>Truncated Atom Feed</title>
	<updated>2026-03-03T00:00:00Z</updated>
	<entry>
		<title>Half an entry</title>
		<summary>This document ends abruptly without closing any element`

// newCandFixtureServer starts a hermetic local HTTP fixture and configures the
// process so loopback requests are allowed. The test environment may define an
// HTTP proxy; the fixture only talks to loopback, so proxy variables are
// cleared and private network access is explicitly allowed for the parsed
// configuration.
func newCandFixtureServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()

	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(key, "")
	}
	t.Setenv("FETCHER_ALLOW_PRIVATE_NETWORKS", "1")

	opts, err := config.NewConfigParser().ParseEnvironmentVariables()
	if err != nil {
		t.Fatalf("Unable to initialize test configuration: %v", err)
	}
	previousConfig := config.Opts
	config.Opts = opts
	t.Cleanup(func() { config.Opts = previousConfig })

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	return server
}

// writeCandFixtureBody writes a fixture response with an explicit
// Content-Length so ResponseHandler.LocalizedError does not treat it as empty.
func writeCandFixtureBody(w http.ResponseWriter, contentType, body string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write([]byte(body))
}

// candDiscoveryHandler wires the soft-404, wrong-header feed, redirect and
// mixed-candidate scenarios used by the discovery tests.
func candDiscoveryHandler() http.Handler {
	mux := http.NewServeMux()

	// --- Candidate responses under /candidates ---------------------------

	mux.HandleFunc("GET /candidates/soft404-atom.xml", func(w http.ResponseWriter, r *http.Request) {
		writeCandFixtureBody(w, "text/html; charset=utf-8", candFixtureSoft404Page)
	})

	mux.HandleFunc("GET /candidates/login.xml", func(w http.ResponseWriter, r *http.Request) {
		writeCandFixtureBody(w, "text/html; charset=utf-8", candFixtureLoginPage)
	})

	mux.HandleFunc("GET /candidates/truncated-atom.xml", func(w http.ResponseWriter, r *http.Request) {
		writeCandFixtureBody(w, "application/atom+xml", candFixtureTruncatedAtom)
	})

	// A genuine RSS feed served with the wrong Content-Type.
	mux.HandleFunc("GET /candidates/wrong-header-rss.xml", func(w http.ResponseWriter, r *http.Request) {
		writeCandFixtureBody(w, "text/html; charset=utf-8", candFixtureRSSFeed)
	})

	// A genuine Atom feed served with a generic binary Content-Type.
	mux.HandleFunc("GET /candidates/octet-atom.xml", func(w http.ResponseWriter, r *http.Request) {
		writeCandFixtureBody(w, "application/octet-stream", candFixtureAtomFeed)
	})

	// A genuine JSON Feed served with a plain-text Content-Type.
	mux.HandleFunc("GET /candidates/wrong-header-json.json", func(w http.ResponseWriter, r *http.Request) {
		writeCandFixtureBody(w, "text/plain; charset=utf-8", candFixtureJSONFeed)
	})

	// A candidate that redirects to the real Atom feed.
	mux.HandleFunc("GET /candidates/redirect-atom.xml", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/candidates/real-atom.xml", http.StatusFound)
	})

	mux.HandleFunc("GET /candidates/real-atom.xml", func(w http.ResponseWriter, r *http.Request) {
		writeCandFixtureBody(w, "application/atom+xml; charset=utf-8", candFixtureRealAtomFeed)
	})

	// A candidate that redirects to a soft-404 HTML page.
	mux.HandleFunc("GET /candidates/redirect-to-soft404.xml", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/candidates/soft404-atom.xml", http.StatusFound)
	})

	// --- Web pages linking candidates ------------------------------------

	mux.HandleFunc("GET /pages/soft404-only", func(w http.ResponseWriter, r *http.Request) {
		page := `<!DOCTYPE html>
<html>
<head>
	<title>Reported website</title>
	<link rel="alternate" type="application/atom+xml" title="Website Atom" href="/candidates/soft404-atom.xml">
</head>
<body><h1>Reported website</h1></body>
</html>`
		writeCandFixtureBody(w, "text/html; charset=utf-8", page)
	})

	mux.HandleFunc("GET /pages/redirect-only", func(w http.ResponseWriter, r *http.Request) {
		page := `<!DOCTYPE html>
<html>
<head>
	<title>Redirect website</title>
	<link rel="alternate" type="application/atom+xml" title="Redirected Atom" href="/candidates/redirect-atom.xml">
</head>
<body><h1>Redirect website</h1></body>
</html>`
		writeCandFixtureBody(w, "text/html; charset=utf-8", page)
	})

	mux.HandleFunc("GET /pages/mixed", func(w http.ResponseWriter, r *http.Request) {
		page := `<!DOCTYPE html>
<html>
<head>
	<title>Mixed candidates page</title>
	<link rel="alternate" type="application/atom+xml" title="Bad Soft 404" href="/candidates/soft404-atom.xml">
	<link rel="alternate" type="application/atom+xml" title="Bad Login Page" href="/candidates/login.xml">
	<link rel="alternate" type="application/atom+xml" title="Bad Truncated Feed" href="/candidates/truncated-atom.xml">
	<link rel="alternate" type="application/rss+xml" title="Wrong Header RSS" href="/candidates/wrong-header-rss.xml">
	<link rel="alternate" type="application/atom+xml" title="Octet Stream Atom" href="/candidates/octet-atom.xml">
	<link rel="alternate" type="application/feed+json" title="Wrong Header JSON Feed" href="/candidates/wrong-header-json.json">
	<link rel="alternate" type="application/atom+xml" title="Redirected Atom" href="/candidates/redirect-atom.xml">
</head>
<body><h1>Mixed candidates</h1></body>
</html>`
		writeCandFixtureBody(w, "text/html; charset=utf-8", page)
	})

	// --- Relative link resolution under /blog/ ---------------------------

	mux.HandleFunc("GET /blog/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/blog/" {
			http.NotFound(w, r)
			return
		}
		page := `<!DOCTYPE html>
<html>
<head>
	<title>Blog</title>
	<link rel="alternate" type="application/rss+xml" title="Relative RSS Feed" href="feed.xml">
</head>
<body><h1>Blog</h1></body>
</html>`
		writeCandFixtureBody(w, "text/html; charset=utf-8", page)
	})

	mux.HandleFunc("GET /blog/feed.xml", func(w http.ResponseWriter, r *http.Request) {
		writeCandFixtureBody(w, "application/rss+xml", candFixtureRSSFeed)
	})

	return mux
}

// candWellKnownHandler reproduces the original report through the well-known
// URL probe: the page advertises no <link> feeds, /atom.xml is a soft 404
// (HTTP 200 HTML) and /rss.xml is a genuine RSS feed with a wrong
// Content-Type.
func candWellKnownHandler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		writeCandFixtureBody(w, "text/html; charset=utf-8", `<!DOCTYPE html>
<html>
<head><title>Plain website</title></head>
<body><h1>Plain website</h1><p>No feed links here.</p></body>
</html>`)
	})

	mux.HandleFunc("GET /atom.xml", func(w http.ResponseWriter, r *http.Request) {
		writeCandFixtureBody(w, "text/html; charset=utf-8", candFixtureSoft404Page)
	})

	mux.HandleFunc("GET /rss.xml", func(w http.ResponseWriter, r *http.Request) {
		writeCandFixtureBody(w, "text/html; charset=utf-8", candFixtureRSSFeed)
	})

	return mux
}

func TestCandDiscoveryDropsSoft404Candidate(t *testing.T) {
	server := newCandFixtureServer(t, candDiscoveryHandler())
	finder := subscription.NewSubscriptionFinder(fetcher.NewRequestBuilder())

	subscriptions, localizedError := finder.FindSubscriptions(server.URL+"/pages/soft404-only", "", "")
	if localizedError != nil {
		t.Fatalf("discovery should not fail for a bad candidate: %v", localizedError.Error())
	}
	if len(subscriptions) != 0 {
		t.Fatalf("soft 404 HTML candidate must not be listed, got %v", subscriptions)
	}
	if finder.IsFeedAlreadyDownloaded() {
		t.Fatal("the HTML page should not be marked as a downloaded feed")
	}
}

func TestCandDiscoveryKeepsRealFeedBehindRedirect(t *testing.T) {
	server := newCandFixtureServer(t, candDiscoveryHandler())
	finder := subscription.NewSubscriptionFinder(fetcher.NewRequestBuilder())

	subscriptions, localizedError := finder.FindSubscriptions(server.URL+"/pages/redirect-only", "", "")
	if localizedError != nil {
		t.Fatalf("discovery failed: %v", localizedError.Error())
	}
	if len(subscriptions) != 1 {
		t.Fatalf("expected exactly one subscription, got %d: %v", len(subscriptions), subscriptions)
	}

	got := subscriptions[0]
	if got.Type != parser.FormatAtom {
		t.Errorf("unexpected type: got %q, want %q", got.Type, parser.FormatAtom)
	}
	if wantURL := server.URL + "/candidates/real-atom.xml"; got.URL != wantURL {
		t.Errorf("candidate URL should be the redirect final address: got %q, want %q", got.URL, wantURL)
	}
}

func TestCandDiscoveryResolvesRelativeFeedURL(t *testing.T) {
	server := newCandFixtureServer(t, candDiscoveryHandler())
	finder := subscription.NewSubscriptionFinder(fetcher.NewRequestBuilder())

	subscriptions, localizedError := finder.FindSubscriptions(server.URL+"/blog/", "", "")
	if localizedError != nil {
		t.Fatalf("discovery failed: %v", localizedError.Error())
	}
	if len(subscriptions) != 1 {
		t.Fatalf("expected exactly one subscription, got %d: %v", len(subscriptions), subscriptions)
	}

	got := subscriptions[0]
	if got.Type != parser.FormatRSS {
		t.Errorf("unexpected type: got %q, want %q", got.Type, parser.FormatRSS)
	}
	if wantURL := server.URL + "/blog/feed.xml"; got.URL != wantURL {
		t.Errorf("relative link should resolve against /blog/: got %q, want %q", got.URL, wantURL)
	}
	if got.Title != "Relative RSS Feed" {
		t.Errorf("link title should be preserved: got %q", got.Title)
	}
}

func TestCandDiscoveryMixedCandidates(t *testing.T) {
	server := newCandFixtureServer(t, candDiscoveryHandler())
	finder := subscription.NewSubscriptionFinder(fetcher.NewRequestBuilder())

	subscriptions, localizedError := finder.FindSubscriptions(server.URL+"/pages/mixed", "", "")
	if localizedError != nil {
		t.Fatalf("discovery failed: %v", localizedError.Error())
	}

	gotByURL := make(map[string]string, len(subscriptions))
	for _, candidate := range subscriptions {
		gotByURL[candidate.URL] = candidate.Type
	}

	want := map[string]string{
		server.URL + "/candidates/wrong-header-rss.xml":   parser.FormatRSS,
		server.URL + "/candidates/octet-atom.xml":         parser.FormatAtom,
		server.URL + "/candidates/wrong-header-json.json": parser.FormatJSON,
		server.URL + "/candidates/real-atom.xml":          parser.FormatAtom, // redirect final address
	}

	if len(subscriptions) != len(want) {
		t.Fatalf("expected %d valid candidates, got %d: %v", len(want), len(subscriptions), subscriptions)
	}

	for wantURL, wantType := range want {
		gotType, found := gotByURL[wantURL]
		if !found {
			t.Errorf("expected real candidate %s (%s) to be retained; got %v", wantURL, wantType, subscriptions)
			continue
		}
		if gotType != wantType {
			t.Errorf("candidate %s: unexpected type %q, want %q", wantURL, gotType, wantType)
		}
	}

	for _, badURL := range []string{
		server.URL + "/candidates/soft404-atom.xml",
		server.URL + "/candidates/login.xml",
		server.URL + "/candidates/truncated-atom.xml",
		server.URL + "/candidates/redirect-to-soft404.xml",
	} {
		if _, listed := gotByURL[badURL]; listed {
			t.Errorf("bad candidate %s must not be listed among valid subscriptions", badURL)
		}
	}
}

func TestCandDiscoveryWellKnownSoft404AndWrongHeader(t *testing.T) {
	server := newCandFixtureServer(t, candWellKnownHandler())
	finder := subscription.NewSubscriptionFinder(fetcher.NewRequestBuilder())

	subscriptions, localizedError := finder.FindSubscriptions(server.URL+"/", "", "")
	if localizedError != nil {
		t.Fatalf("discovery failed: %v", localizedError.Error())
	}

	if len(subscriptions) != 1 {
		t.Fatalf("expected only the valid /rss.xml candidate, got %d: %v", len(subscriptions), subscriptions)
	}

	got := subscriptions[0]
	if wantURL := server.URL + "/rss.xml"; got.URL != wantURL {
		t.Errorf("unexpected subscription URL: got %q, want %q", got.URL, wantURL)
	}
	if got.Type != parser.FormatRSS {
		t.Errorf("unexpected subscription type: got %q, want %q", got.Type, parser.FormatRSS)
	}
}
