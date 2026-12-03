// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"miniflux.app/v2/internal/model"
)

// Fingerprint hashes the desired-state fields managed by the manifest. The
// same function is applied to rows read back from the database, so a sync
// can tell whether a managed row still matches what was last applied:
// equal fingerprints mean nobody edited the row manually and a new manifest
// version can be applied safely; different fingerprints mean a human edited
// the row, which is reported as drift instead of being overwritten.
//
// Credentials are deliberately excluded: the database only stores the
// resolved username/password, not the credential reference, so including
// the reference would make live-row fingerprints impossible to compute.
// Credential rotation is detected by direct value comparison during sync,
// and no secret material is ever written to the managed state tables.
func categoryFingerprint(category *Category) string {
	return digest(canonicalCategory(category.Title, category.HideGlobally))
}

// liveCategoryFingerprint computes the same fingerprint for a category row
// read from the database.
func liveCategoryFingerprint(category *model.Category) string {
	return digest(canonicalCategory(category.Title, category.HideGlobally))
}

func canonicalCategory(title string, hideGlobally bool) string {
	var builder strings.Builder
	builder.WriteString("v1|category\n")
	builder.WriteString("title=")
	builder.WriteString(title)
	builder.WriteString("\nhide_globally=")
	builder.WriteString(boolString(hideGlobally))
	return builder.String()
}

func feedFingerprint(feed *Feed) string {
	return digest(canonicalFeed(
		feed.Title, feed.FeedURL, feed.SiteURL, strings.ToLower(feed.Category),
		feed.Disabled, feed.Crawler, feed.IgnoreHTTPCache,
		feed.AllowSelfSignedCertificates, feed.FetchViaProxy, feed.HideGlobally,
		feed.DisableHTTP2, feed.NoMediaPlayer, feed.IgnoreEntryUpdates,
		feed.UserAgent, feed.Cookie, feed.ScraperRules, feed.RewriteRules,
		feed.BlocklistRules, feed.KeeplistRules, feed.BlockFilterEntryRules,
		feed.KeepFilterEntryRules, feed.URLRewriteRules, feed.ProxyURL,
	))
}

// liveFeedFingerprint computes the same fingerprint for a feed row read
// from the database. categoryTitle is the title of the row's category.
func liveFeedFingerprint(feed *model.Feed, categoryTitle string) string {
	return digest(canonicalFeed(
		feed.Title, feed.FeedURL, feed.SiteURL, strings.ToLower(categoryTitle),
		feed.Disabled, feed.Crawler, feed.IgnoreHTTPCache,
		feed.AllowSelfSignedCertificates, feed.FetchViaProxy, feed.HideGlobally,
		feed.DisableHTTP2, feed.NoMediaPlayer, feed.IgnoreEntryUpdates,
		feed.UserAgent, feed.Cookie, feed.ScraperRules, feed.RewriteRules,
		feed.BlocklistRules, feed.KeeplistRules, feed.BlockFilterEntryRules,
		feed.KeepFilterEntryRules, feed.UrlRewriteRules, feed.ProxyURL,
	))
}

func canonicalFeed(
	title, feedURL, siteURL, category string,
	disabled, crawler, ignoreHTTPCache, allowSelfSignedCertificates,
	fetchViaProxy, hideGlobally, disableHTTP2, noMediaPlayer, ignoreEntryUpdates bool,
	userAgent, cookie, scraperRules, rewriteRules, blocklistRules, keeplistRules,
	blockFilterEntryRules, keepFilterEntryRules, urlRewriteRules, proxyURL string,
) string {
	var builder strings.Builder
	builder.WriteString("v1|feed\n")
	builder.WriteString("title=")
	builder.WriteString(title)
	builder.WriteString("\nfeed_url=")
	builder.WriteString(feedURL)
	builder.WriteString("\nsite_url=")
	builder.WriteString(siteURL)
	builder.WriteString("\ncategory=")
	builder.WriteString(category)
	builder.WriteString("\ndisabled=")
	builder.WriteString(boolString(disabled))
	builder.WriteString("\ncrawler=")
	builder.WriteString(boolString(crawler))
	builder.WriteString("\nignore_http_cache=")
	builder.WriteString(boolString(ignoreHTTPCache))
	builder.WriteString("\nallow_self_signed_certificates=")
	builder.WriteString(boolString(allowSelfSignedCertificates))
	builder.WriteString("\nfetch_via_proxy=")
	builder.WriteString(boolString(fetchViaProxy))
	builder.WriteString("\nhide_globally=")
	builder.WriteString(boolString(hideGlobally))
	builder.WriteString("\ndisable_http2=")
	builder.WriteString(boolString(disableHTTP2))
	builder.WriteString("\nno_media_player=")
	builder.WriteString(boolString(noMediaPlayer))
	builder.WriteString("\nignore_entry_updates=")
	builder.WriteString(boolString(ignoreEntryUpdates))
	builder.WriteString("\nuser_agent=")
	builder.WriteString(userAgent)
	builder.WriteString("\ncookie=")
	builder.WriteString(cookie)
	builder.WriteString("\nscraper_rules=")
	builder.WriteString(scraperRules)
	builder.WriteString("\nrewrite_rules=")
	builder.WriteString(rewriteRules)
	builder.WriteString("\nblocklist_rules=")
	builder.WriteString(blocklistRules)
	builder.WriteString("\nkeeplist_rules=")
	builder.WriteString(keeplistRules)
	builder.WriteString("\nblock_filter_entry_rules=")
	builder.WriteString(blockFilterEntryRules)
	builder.WriteString("\nkeep_filter_entry_rules=")
	builder.WriteString(keepFilterEntryRules)
	builder.WriteString("\nurlrewrite_rules=")
	builder.WriteString(urlRewriteRules)
	builder.WriteString("\nproxy_url=")
	builder.WriteString(proxyURL)
	return builder.String()
}

func digest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func boolString(value bool) string {
	if value {
		return "1"
	}
	return "0"
}
