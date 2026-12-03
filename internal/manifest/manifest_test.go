// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeURL(t *testing.T) {
	testCases := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "already canonical", input: "https://example.com/feed.xml", want: "https://example.com/feed.xml"},
		{name: "uppercase scheme and host", input: "HTTPS://EXAMPLE.COM/feed.xml", want: "https://example.com/feed.xml"},
		{name: "default https port removed", input: "https://example.com:443/feed.xml", want: "https://example.com/feed.xml"},
		{name: "default http port removed", input: "http://example.com:80/feed.xml", want: "http://example.com/feed.xml"},
		{name: "non-default port kept", input: "https://example.com:8443/feed.xml", want: "https://example.com:8443/feed.xml"},
		{name: "fragment removed", input: "https://example.com/feed.xml#section", want: "https://example.com/feed.xml"},
		{name: "surrounding whitespace trimmed", input: "  https://example.com/feed.xml  ", want: "https://example.com/feed.xml"},
		{name: "query parameters kept", input: "https://example.com/feed.xml?token=abc&format=rss", want: "https://example.com/feed.xml?token=abc&format=rss"},
		{name: "trailing slash is significant", input: "https://example.com/feed/", want: "https://example.com/feed/"},
		{name: "ftp scheme rejected", input: "ftp://example.com/feed.xml", wantErr: true},
		{name: "relative URL rejected", input: "/feed.xml", wantErr: true},
		{name: "empty URL rejected", input: "", wantErr: true},
		{name: "embedded userinfo rejected", input: "https://user:pass@example.com/feed.xml", wantErr: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeURL(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error for %q, got %q", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("NormalizeURL(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestNormalizeURLIsStable(t *testing.T) {
	raw := "HTTPS://Example.COM:443/Feed.xml?x=1#frag"
	once, err := NormalizeURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	twice, err := NormalizeURL(once)
	if err != nil {
		t.Fatal(err)
	}
	if once != twice {
		t.Fatalf("normalization is not idempotent: %q != %q", once, twice)
	}
}

func writeTempFile(t *testing.T, name, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

const validManifest = `{
	"version": 1,
	"users": [
		{
			"username": "Alice",
			"categories": [
				{"title": "Tech", "hide_globally": false},
				{"title": "News"}
			],
			"feeds": [
				{
					"title": "Example Blog",
					"feed_url": "HTTPS://Example.COM:443/blog/feed.xml#frag",
					"site_url": "https://example.com/",
					"category": "tech",
					"disabled": true,
					"credential_ref": "example"
				},
				{
					"title": "World News",
					"feed_url": "https://news.example.org/rss",
					"category": "News"
				}
			]
		}
	]
}`

const validSecrets = `{
	"credentials": {
		"example": {"username": "svc", "password": "s3cr3t"}
	}
}`

func TestLoadNormalizesAndValidates(t *testing.T) {
	manifestPath := writeTempFile(t, "manifest.json", validManifest, 0o644)
	secretsPath := writeTempFile(t, "secrets.json", validSecrets, 0o600)

	loaded, secrets, err := Load(manifestPath, secretsPath)
	if err != nil {
		t.Fatalf("Load returned an unexpected error: %v", err)
	}

	if loaded.Users[0].Username != "alice" {
		t.Fatalf("username should be lowercased, got %q", loaded.Users[0].Username)
	}

	feed := loaded.Users[0].Feeds[0]
	if feed.FeedURL != "https://example.com/blog/feed.xml" {
		t.Fatalf("feed URL should be normalized, got %q", feed.FeedURL)
	}
	if feed.Category != "tech" {
		t.Fatalf("category should be trimmed, got %q", feed.Category)
	}

	credential := secrets["example"]
	if credential.Username != "svc" || credential.Password != "s3cr3t" {
		t.Fatalf("credential not loaded correctly: %+v", credential)
	}
}

func TestLoadRejectsWorldReadableSecretsFile(t *testing.T) {
	manifestPath := writeTempFile(t, "manifest.json", validManifest, 0o644)
	secretsPath := writeTempFile(t, "secrets.json", validSecrets, 0o644)

	if _, _, err := Load(manifestPath, secretsPath); err == nil {
		t.Fatal("expected a permission error for a world-readable secrets file")
	} else if !strings.Contains(err.Error(), "owner-only") {
		t.Fatalf("expected an owner-only permission error, got: %v", err)
	}
}

func TestLoadRejectsSymlinkedSecretsFile(t *testing.T) {
	manifestPath := writeTempFile(t, "manifest.json", validManifest, 0o644)
	target := writeTempFile(t, "target.json", validSecrets, 0o600)
	linkPath := filepath.Join(t.TempDir(), "secrets-link.json")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatal(err)
	}

	if _, _, err := Load(manifestPath, linkPath); err == nil {
		t.Fatal("expected an error for a symlinked secrets file")
	}
}

func TestLoadValidationFailures(t *testing.T) {
	secretsPath := writeTempFile(t, "secrets.json", validSecrets, 0o600)

	testCases := []struct {
		name     string
		manifest string
	}{
		{
			name:     "wrong version",
			manifest: `{"version": 2, "users": [{"username": "a", "categories": [{"title": "C"}], "feeds": [{"title": "f", "feed_url": "https://x.test/rss", "category": "C"}]}]}`,
		},
		{
			name:     "no users",
			manifest: `{"version": 1, "users": []}`,
		},
		{
			name:     "duplicated username",
			manifest: `{"version": 1, "users": [{"username": "a", "categories": [{"title": "C"}], "feeds": [{"title": "f", "feed_url": "https://x.test/rss", "category": "C"}]}, {"username": "A", "categories": [{"title": "C"}], "feeds": [{"title": "f2", "feed_url": "https://y.test/rss", "category": "C"}]}]}`,
		},
		{
			name:     "duplicated category",
			manifest: `{"version": 1, "users": [{"username": "a", "categories": [{"title": "C"}, {"title": "c"}], "feeds": [{"title": "f", "feed_url": "https://x.test/rss", "category": "C"}]}]}`,
		},
		{
			name:     "feed references undeclared category",
			manifest: `{"version": 1, "users": [{"username": "a", "categories": [{"title": "C"}], "feeds": [{"title": "f", "feed_url": "https://x.test/rss", "category": "Other"}]}]}`,
		},
		{
			name:     "duplicated feed URL after normalization",
			manifest: `{"version": 1, "users": [{"username": "a", "categories": [{"title": "C"}], "feeds": [{"title": "f1", "feed_url": "https://x.test/rss", "category": "C"}, {"title": "f2", "feed_url": "HTTPS://X.TEST:443/rss", "category": "C"}]}]}`,
		},
		{
			name:     "invalid feed URL",
			manifest: `{"version": 1, "users": [{"username": "a", "categories": [{"title": "C"}], "feeds": [{"title": "f", "feed_url": "not-a-url", "category": "C"}]}]}`,
		},
		{
			name:     "unknown credential reference",
			manifest: `{"version": 1, "users": [{"username": "a", "categories": [{"title": "C"}], "feeds": [{"title": "f", "feed_url": "https://x.test/rss", "category": "C", "credential_ref": "missing"}]}]}`,
		},
		{
			name:     "invalid regex rule",
			manifest: `{"version": 1, "users": [{"username": "a", "categories": [{"title": "C"}], "feeds": [{"title": "f", "feed_url": "https://x.test/rss", "category": "C", "blocklist_rules": "("}]}]}`,
		},
		{
			name:     "unknown JSON field",
			manifest: `{"version": 1, "unexpected": true, "users": []}`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			manifestPath := writeTempFile(t, "manifest.json", tc.manifest, 0o644)
			if _, _, err := Load(manifestPath, secretsPath); err == nil {
				t.Fatal("expected a validation error")
			}
		})
	}
}

func TestLoadWithoutSecretsFileRejectsCredentialReferences(t *testing.T) {
	manifestPath := writeTempFile(t, "manifest.json", `{
		"version": 1,
		"users": [{"username": "a", "categories": [{"title": "C"}], "feeds": [{"title": "f", "feed_url": "https://x.test/rss", "category": "C", "credential_ref": "example"}]}]
	}`, 0o644)

	if _, _, err := Load(manifestPath, ""); err == nil {
		t.Fatal("expected an error when a credential reference has no secrets file")
	}
}

func TestFingerprintsAreStable(t *testing.T) {
	category := &Category{Title: "Tech", HideGlobally: true}
	feed := &Feed{
		Title:    "Example",
		FeedURL:  "https://example.com/rss",
		Category: "Tech",
		Disabled: true,
	}

	if categoryFingerprint(category) != categoryFingerprint(category) {
		t.Fatal("category fingerprints are not deterministic")
	}
	if feedFingerprint(feed) != feedFingerprint(feed) {
		t.Fatal("feed fingerprints are not deterministic")
	}

	changed := *feed
	changed.Disabled = false
	if feedFingerprint(feed) == feedFingerprint(&changed) {
		t.Fatal("fingerprint must change when a managed attribute changes")
	}
}
