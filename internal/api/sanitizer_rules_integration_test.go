// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	miniflux "miniflux.app/v2/client"
	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/http/server/servertest"
)

// maliciousEntryContent is the payload served inside every feed item. It
// combines the legitimate syntax-highlighting class the feature is meant to
// preserve with the three attack classes the feature must never allow:
// event handlers, javascript: links and an unvetted inline style.
const maliciousEntryContent = `<pre><code class="language-go" onclick="alert('xss')">fmt.Println("hello")</code></pre>` +
	`<a href="javascript:alert(1)" title="evil">bad link</a>` +
	`<p style="color: red; position: expression(alert(1))">styled</p>` +
	`<mark data-note="highlighted">mark</mark>`

// newSanitizerFeedServer serves a single-item RSS feed whose entry embeds
// the malicious payload, so the same raw content can be subscribed to twice
// with different sanitizer rule sets.
func newSanitizerFeedServer(t *testing.T) *httptest.Server {
	t.Helper()

	serveFeed := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
<channel>
	<title>Sanitizer Acceptance Feed</title>
	<link>%[1]s</link>
	<description>Feed used by the custom sanitizer rules acceptance tests</description>
	<item>
		<guid isPermaLink="false">entry-1</guid>
		<title>Entry 1</title>
		<link>%[1]sentry</link>
		<pubDate>Wed, 01 Jan 2025 10:00:00 +0000</pubDate>
		<description><![CDATA[%[2]s]]></description>
	</item>
</channel>
</rss>`, r.Host, maliciousEntryContent)
	}

	mux := http.NewServeMux()
	// Two distinct URLs serving identical content, so one user can hold two
	// subscriptions to it with different sanitizer rules.
	mux.HandleFunc("GET /feed-a.xml", serveFeed)
	mux.HandleFunc("GET /feed-b.xml", serveFeed)

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func firstEntryContent(t *testing.T, client *miniflux.Client, feedID int64) string {
	t.Helper()

	results, err := client.FeedEntries(feedID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(results.Entries) != 1 {
		t.Fatalf(`Expected 1 entry, got %d`, len(results.Entries))
	}
	return results.Entries[0].Content
}

// TestSanitizerRulesTwoSubscriptionsAcceptance exercises the feature against
// two subscriptions pointing at the same malicious feed:
//   - subscription A allows code.class, which preserves the syntax
//     highlighting class while every dangerous construct stays stripped;
//   - subscription B has no custom rule, so it keeps the legacy output and
//     drops the class;
//   - saving an event-handler or script-tag rule is rejected at validation;
//   - a forced re-fetch re-runs the same sanitizer strategy, so a rule change
//     cannot resurrect content that was previously stripped.
func TestSanitizerRulesTwoSubscriptionsAcceptance(t *testing.T) {
	server := newSanitizerFeedServer(t)
	client, _ := newRegularUser(t)
	category, err := client.CreateCategory("Sanitizer acceptance")
	if err != nil {
		t.Fatal(err)
	}

	// Subscription A: narrow per-feed rule allowing the code class only.
	feedA, err := client.CreateFeed(&miniflux.FeedCreationRequest{
		FeedURL:             server.URL + "/feed-a.xml",
		CategoryID:          category.ID,
		SanitizerAllowRules: "code.class",
	})
	if err != nil {
		t.Fatalf("creating subscription A failed: %v", err)
	}

	contentA := firstEntryContent(t, client, feedA)

	// The legitimate syntax-highlighting class must survive.
	if !strings.Contains(contentA, `class="language-go"`) {
		t.Errorf("subscription A: expected language-go class to be preserved, got: %s", contentA)
	}

	// The three attack classes must all be stripped.
	lowerA := strings.ToLower(contentA)
	for _, forbidden := range []string{"onclick", "javascript:", "expression(", "<mark", "data-note"} {
		if strings.Contains(lowerA, forbidden) {
			t.Errorf("subscription A: dangerous content %q must be stripped, got: %s", forbidden, contentA)
		}
	}

	// Subscription B: no custom rule -> legacy behavior, class is dropped.
	feedB, err := client.CreateFeed(&miniflux.FeedCreationRequest{
		FeedURL:    server.URL + "/feed-b.xml",
		CategoryID: category.ID,
	})
	if err != nil {
		t.Fatalf("creating subscription B failed: %v", err)
	}

	contentB := firstEntryContent(t, client, feedB)
	if strings.Contains(contentB, "language-go") {
		t.Errorf("subscription B: class must be stripped without a custom rule (legacy behavior), got: %s", contentB)
	}
	for _, forbidden := range []string{"onclick", "javascript:", "expression("} {
		if strings.Contains(strings.ToLower(contentB), forbidden) {
			t.Errorf("subscription B: dangerous content %q must be stripped, got: %s", forbidden, contentB)
		}
	}

	// The custom rule must be persisted and exposed on the feed resource.
	persistedFeed, err := client.Feed(feedA)
	if err != nil {
		t.Fatal(err)
	}
	if persistedFeed.SanitizerAllowRules != "code.class" {
		t.Errorf(`expected persisted rule "code.class", got %q`, persistedFeed.SanitizerAllowRules)
	}

	// Validation: dangerous rules are rejected on both create and update.
	// Query strings keep each rejected URL distinct so validation (not a
	// duplicate-feed error) is what answers the request.
	invalidFeedURL := server.URL + "/feed-b.xml?invalid=1"
	for index, rawRules := range []string{"code.onclick", "script", "a.href\ncode.onload", "p.style\niframe.src"} {
		if _, err := client.CreateFeed(&miniflux.FeedCreationRequest{
			FeedURL:             invalidFeedURL + fmt.Sprintf("&i=%d", index),
			CategoryID:          category.ID,
			SanitizerAllowRules: rawRules,
		}); err == nil {
			t.Errorf("creating a feed with rule %q must be rejected", rawRules)
		}

		if _, err := client.UpdateFeed(feedB, &miniflux.FeedModificationRequest{
			SanitizerAllowRules: new(rawRules),
		}); err == nil {
			t.Errorf("updating a feed with rule %q must be rejected", rawRules)
		}
	}

	// Widen subscription A, then force a full re-fetch. The newly allowed
	// attribute appears, while the dangerous content can never come back
	// because every sanitization pass re-validates the same raw payload.
	if _, err := client.UpdateFeed(feedA, &miniflux.FeedModificationRequest{
		SanitizerAllowRules: new("code.class\nmark.data-note"),
	}); err != nil {
		t.Fatalf("widening subscription A rules failed: %v", err)
	}

	if err := client.ForceRefreshFeed(feedA); err != nil {
		t.Fatalf("force refresh failed: %v", err)
	}

	contentARefreshed := firstEntryContent(t, client, feedA)
	if !strings.Contains(contentARefreshed, `class="language-go"`) {
		t.Errorf("after refresh: language-go class must remain, got: %s", contentARefreshed)
	}
	if !strings.Contains(contentARefreshed, `data-note="highlighted"`) {
		t.Errorf("after refresh: newly allowed data-note attribute must appear, got: %s", contentARefreshed)
	}
	for _, forbidden := range []string{"onclick", "javascript:", "expression("} {
		if strings.Contains(strings.ToLower(contentARefreshed), forbidden) {
			t.Errorf("after refresh: previously stripped content %q must not be resurrected, got: %s", forbidden, contentARefreshed)
		}
	}
}

// TestSanitizerGlobalRulesInheritAndNarrowOverride checks the administrator
// level rules and the per-subscription narrower override through a dedicated
// non-parallel test, because it mutates the process-wide configuration.
func TestSanitizerGlobalRulesInheritAndNarrowOverride(t *testing.T) {
	servertest.Require(t)

	originalRules := config.Opts.SanitizerAllowRules()
	config.Opts.SetSanitizerAllowRules("code.class\nmark.data-note")
	t.Cleanup(func() { config.Opts.SetSanitizerAllowRules(originalRules) })

	server := newSanitizerFeedServer(t)
	client, _ := newRegularUser(t)
	category, err := client.CreateCategory("Sanitizer global rules")
	if err != nil {
		t.Fatal(err)
	}

	// Inheriting subscription: no override, global rules apply.
	inheritingFeed, err := client.CreateFeed(&miniflux.FeedCreationRequest{
		FeedURL:    server.URL + "/feed-a.xml?inherit=1",
		CategoryID: category.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	inherited := firstEntryContent(t, client, inheritingFeed)
	if !strings.Contains(inherited, `class="language-go"`) || !strings.Contains(inherited, `data-note="highlighted"`) {
		t.Errorf("global rules should be inherited, got: %s", inherited)
	}
	for _, forbidden := range []string{"onclick", "javascript:", "expression("} {
		if strings.Contains(strings.ToLower(inherited), forbidden) {
			t.Errorf("inherited rules must still strip %q, got: %s", forbidden, inherited)
		}
	}

	// Narrowing subscription: override only allows code.class, so the
	// globally allowed mark.data-note must be dropped.
	narrowFeed, err := client.CreateFeed(&miniflux.FeedCreationRequest{
		FeedURL:             server.URL + "/feed-b.xml?narrow=1",
		CategoryID:          category.ID,
		SanitizerAllowRules: "code.class",
	})
	if err != nil {
		t.Fatal(err)
	}
	narrowed := firstEntryContent(t, client, narrowFeed)
	if !strings.Contains(narrowed, `class="language-go"`) {
		t.Errorf("narrow override should keep code.class, got: %s", narrowed)
	}
	if strings.Contains(narrowed, "data-note") {
		t.Errorf("narrow override must remove the globally allowed data-note, got: %s", narrowed)
	}

	// Removing the override returns to inheriting the global rules after a
	// forced re-fetch.
	if _, err := client.UpdateFeed(narrowFeed, &miniflux.FeedModificationRequest{
		SanitizerAllowRules: new(""),
	}); err != nil {
		t.Fatal(err)
	}
	if err := client.ForceRefreshFeed(narrowFeed); err != nil {
		t.Fatal(err)
	}
	reset := firstEntryContent(t, client, narrowFeed)
	if !strings.Contains(reset, `data-note="highlighted"`) {
		t.Errorf("clearing the override should restore global rules, got: %s", reset)
	}
}
