// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package manifest implements the administrator-managed subscription
// manifest: a validated, declarative list of categories and feeds that is
// applied idempotently for the target users.
package manifest // import "miniflux.app/v2/internal/manifest"

import (
	"fmt"
	"net"
	"net/url"
	"strings"

	"miniflux.app/v2/internal/urllib"
)

// Manifest is the top-level subscription manifest document.
type Manifest struct {
	// Version is the manifest schema version. Only version 1 is supported.
	Version int `json:"version"`

	// Users groups the desired subscriptions by target username.
	Users []UserSubscriptions `json:"users"`
}

// UserSubscriptions is the desired set of categories and feeds for one user.
type UserSubscriptions struct {
	// Username identifies the target Miniflux user.
	Username string `json:"username"`

	// Categories are the managed categories for the user, keyed by title.
	Categories []Category `json:"categories"`

	// Feeds are the managed feeds for the user.
	Feeds []Feed `json:"feeds"`
}

// Category is a managed category declaration.
type Category struct {
	// Title is the unique, case-insensitive category name.
	Title string `json:"title"`

	// HideGlobally hides the category from the global shared feed page.
	HideGlobally bool `json:"hide_globally,omitempty"`
}

// Feed is a managed feed declaration.
type Feed struct {
	// Title is the feed title stored in the database.
	Title string `json:"title"`

	// FeedURL is the absolute HTTP(S) URL of the feed. It is normalized
	// before being used as the idempotency key.
	FeedURL string `json:"feed_url"`

	// SiteURL is the optional website URL associated with the feed.
	SiteURL string `json:"site_url,omitempty"`

	// Category is the title of the category the feed belongs to. It must
	// reference one of the categories declared for the same user.
	Category string `json:"category"`

	// Disabled pauses the feed without deleting it.
	Disabled bool `json:"disabled,omitempty"`

	// Crawler enables the web page crawler for entries of this feed.
	Crawler bool `json:"crawler,omitempty"`

	// IgnoreHTTPCapture bypasses HTTP cache headers when refreshing.
	IgnoreHTTPCache bool `json:"ignore_http_cache,omitempty"`

	// AllowSelfSignedCertificates accepts self-signed TLS certificates.
	AllowSelfSignedCertificates bool `json:"allow_self_signed_certificates,omitempty"`

	// FetchViaProxy routes feed refreshes through the application proxy.
	FetchViaProxy bool `json:"fetch_via_proxy,omitempty"`

	// HideGlobally hides the feed from the global shared feed page.
	HideGlobally bool `json:"hide_globally,omitempty"`

	// DisableHTTP2 forces HTTP/1.1 for feed refreshes.
	DisableHTTP2 bool `json:"disable_http2,omitempty"`

	// NoMediaPlayer disables the built-in audio/video player.
	NoMediaPlayer bool `json:"no_media_player,omitempty"`

	// IgnoreEntryUpdates never refreshes already-stored entries.
	IgnoreEntryUpdates bool `json:"ignore_entry_updates,omitempty"`

	// UserAgent overrides the default HTTP user agent.
	UserAgent string `json:"user_agent,omitempty"`

	// Cookie is an optional HTTP cookie sent when refreshing the feed.
	Cookie string `json:"cookie,omitempty"`

	// ScraperRules selects page content when crawling.
	ScraperRules string `json:"scraper_rules,omitempty"`

	// RewriteRules rewrites entry content.
	RewriteRules string `json:"rewrite_rules,omitempty"`

	// BlocklistRules filters entries out by regular expressions.
	BlocklistRules string `json:"blocklist_rules,omitempty"`

	// KeeplistRules keeps only entries matching the regular expressions.
	KeeplistRules string `json:"keeplist_rules,omitempty"`

	// BlockFilterEntryRules filters entries out by filter rules.
	BlockFilterEntryRules string `json:"block_filter_entry_rules,omitempty"`

	// KeepFilterEntryRules keeps only entries matching the filter rules.
	KeepFilterEntryRules string `json:"keep_filter_entry_rules,omitempty"`

	// URLRewriteRules rewrites entry URLs.
	URLRewriteRules string `json:"urlrewrite_rules,omitempty"`

	// ProxyURL is an optional feed-specific HTTP(S)/SOCKS5 proxy.
	ProxyURL string `json:"proxy_url,omitempty"`

	// CredentialRef names an entry in the protected secrets file whose
	// username/password are used when refreshing the feed. It never
	// contains the credentials themselves.
	CredentialRef string `json:"credential_ref,omitempty"`
}

// Credential is a username/password pair loaded from the protected secrets
// file. It is intentionally not JSON-serialized anywhere by this package.
type Credential struct {
	Username string `json:"-"`
	Password string `json:"-"`
}

// NormalizeURL returns the canonical form of a feed URL used as the
// idempotency key. Normalization is deliberately conservative: the scheme
// and host are lowercased, default ports removed, empty/fragment-only parts
// trimmed and surrounding whitespace dropped. Query parameters are kept
// because feeds commonly use tokens or feed identifiers in them.
func NormalizeURL(rawURL string) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	lowercased := strings.ToLower(rawURL)
	if !strings.HasPrefix(lowercased, "http://") && !strings.HasPrefix(lowercased, "https://") {
		return "", fmt.Errorf("manifest: %q is not an absolute http(s) URL", rawURL)
	}

	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("manifest: unable to parse URL %q: %w", rawURL, err)
	}
	if !parsedURL.IsAbs() || parsedURL.Host == "" {
		return "", fmt.Errorf("manifest: %q is not an absolute http(s) URL", rawURL)
	}

	// Reject embedded credentials: feed credentials must come exclusively
	// from the protected secrets file, never from a manifest URL where they
	// could be copied into logs or backups.
	if parsedURL.User != nil {
		return "", fmt.Errorf("manifest: URL %q must not embed credentials, use credential_ref with a protected secrets file", rawURL)
	}

	parsedURL.Scheme = strings.ToLower(parsedURL.Scheme)
	parsedURL.Host = normalizeHost(parsedURL)
	parsedURL.Fragment = ""

	normalized := parsedURL.String()
	if !urllib.IsAbsoluteURL(normalized) {
		return "", fmt.Errorf("manifest: normalized URL %q is not an absolute http(s) URL", normalized)
	}
	return normalized, nil
}

func normalizeHost(parsedURL *url.URL) string {
	host := strings.ToLower(parsedURL.Hostname())
	port := parsedURL.Port()

	// Drop the port when it is the default for the scheme.
	switch {
	case port == "80" && parsedURL.Scheme == "http":
		port = ""
	case port == "443" && parsedURL.Scheme == "https":
		port = ""
	}

	// net.JoinHostPort adds the brackets required for IPv6 literals.
	if port != "" {
		return net.JoinHostPort(host, port)
	}
	return host
}
