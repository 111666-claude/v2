// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mediaproxy // import "miniflux.app/v2/internal/mediaproxy"

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"os"
	"strings"
	"testing"

	"miniflux.app/v2/internal/config"
)

func configureMediaProxyTestOptions(t *testing.T) {
	t.Helper()

	os.Clearenv()
	t.Setenv("MEDIA_PROXY_MODE", "all")
	t.Setenv("MEDIA_PROXY_RESOURCE_TYPES", "image,audio,video")
	t.Setenv("MEDIA_PROXY_PRIVATE_KEY", "ip-family-test-key")
	t.Setenv("BASE_URL", "http://miniflux.test/")

	parser := config.NewConfigParser()
	opts, err := parser.ParseEnvironmentVariables()
	if err != nil {
		t.Fatalf("config parsing failure: %v", err)
	}
	config.Opts = opts
}

// TestProxifyRelativeURL_AutomaticKeepsLegacyFormat proves an automatic feed
// produces the exact historical URL (no family prefix), so existing links and
// caches remain valid.
func TestProxifyRelativeURL_AutomaticKeepsLegacyFormat(t *testing.T) {
	configureMediaProxyTestOptions(t)

	legacy := ProxifyRelativeURL("http://example.test/a.png")
	automatic := ProxifyRelativeURLWithIPAddressFamily("http://example.test/a.png", "")

	if legacy != automatic {
		t.Fatalf("automatic mode must keep the legacy URL format:\nlegacy:    %q\nautomatic: %q", legacy, automatic)
	}
}

// TestProxifyRelativeURL_FamilyIsSignedAndRoundTrips proves the family travels
// inside the HMAC-signed payload and decodes back correctly.
func TestProxifyRelativeURL_FamilyIsSignedAndRoundTrips(t *testing.T) {
	configureMediaProxyTestOptions(t)

	const mediaURL = "http://example.test/a.png"

	for _, family := range []string{"ipv4", "ipv6"} {
		proxified := ProxifyRelativeURLWithIPAddressFamily(mediaURL, family)

		parts := strings.Split(proxified, "/proxy/")
		if len(parts) != 2 {
			t.Fatalf("unexpected proxy URL %q", proxified)
		}
		segments := strings.SplitN(parts[1], "/", 2)
		if len(segments) != 2 {
			t.Fatalf("unexpected proxy path segments in %q", proxified)
		}

		digest, err := base64.URLEncoding.DecodeString(segments[0])
		if err != nil {
			t.Fatalf("unable to decode digest: %v", err)
		}
		payload, err := base64.URLEncoding.DecodeString(segments[1])
		if err != nil {
			t.Fatalf("unable to decode payload: %v", err)
		}

		// The family prefix must be part of the signed content.
		mac := hmac.New(sha256.New, config.Opts.MediaProxyPrivateKey())
		mac.Write(payload)
		if !hmac.Equal(digest, mac.Sum(nil)) {
			t.Fatalf("the digest does not cover the family-prefixed payload for %q", family)
		}

		gotFamily, gotURL := DecodeSignedMediaURL(payload)
		if gotFamily != family {
			t.Errorf("decoded family = %q, want %q", gotFamily, family)
		}
		if gotURL != mediaURL {
			t.Errorf("decoded media URL = %q, want %q", gotURL, mediaURL)
		}
	}
}

// TestProxifyRelativeURL_FamilyCannotBeForged proves changing the family
// prefix after signing invalidates the HMAC, so a client cannot escalate from
// one family to another by editing the URL.
func TestProxifyRelativeURL_FamilyCannotBeForged(t *testing.T) {
	configureMediaProxyTestOptions(t)

	const mediaURL = "http://example.test/a.png"
	ipv4URL := ProxifyRelativeURLWithIPAddressFamily(mediaURL, "ipv4")
	ipv6URL := ProxifyRelativeURLWithIPAddressFamily(mediaURL, "ipv6")

	if ipv4URL == ipv6URL {
		t.Fatal("different families must produce different proxy URLs")
	}

	// Tamper with the payload prefix while reusing the original digest.
	parts := strings.SplitN(ipv4URL, "/proxy/", 2)
	segments := strings.SplitN(parts[1], "/", 2)
	tamperedPayload := base64.URLEncoding.EncodeToString([]byte(ipFamilyPrefixIPv6 + mediaURL))
	tamperedURL := parts[0] + "/proxy/" + segments[0] + "/" + tamperedPayload

	mac := hmac.New(sha256.New, config.Opts.MediaProxyPrivateKey())
	mac.Write([]byte(ipFamilyPrefixIPv6 + mediaURL))
	expectedDigest := mac.Sum(nil)

	originalDigest, _ := base64.URLEncoding.DecodeString(segments[0])
	if hmac.Equal(originalDigest, expectedDigest) {
		t.Fatal("a forged family prefix must not validate against the original digest")
	}

	// Sanity: the tampered URL is structurally different from the valid IPv6 one.
	if tamperedURL == ipv6URL {
		t.Fatal("tampering produced an unexpectedly valid URL")
	}
}

func TestDecodeSignedMediaURL_LegacyPayload(t *testing.T) {
	family, mediaURL := DecodeSignedMediaURL([]byte("http://example.test/legacy.png"))
	if family != "" {
		t.Errorf("legacy payload must decode to the automatic family, got %q", family)
	}
	if mediaURL != "http://example.test/legacy.png" {
		t.Errorf("legacy payload URL mismatch: %q", mediaURL)
	}
}

// TestRewriteDocumentWithFamily_PropagatesSelection proves the family reaches
// every rewritten media URL in an HTML document.
func TestRewriteDocumentWithFamily_PropagatesSelection(t *testing.T) {
	configureMediaProxyTestOptions(t)

	input := `<p><img src="http://example.test/a.png"></p>`
	output := RewriteDocumentWithRelativeProxyURLAndIPAddressFamily(input, "ipv6")

	if !strings.Contains(output, "/proxy/") {
		t.Fatalf("expected a proxified URL, got %q", output)
	}

	start := strings.Index(output, "/proxy/")
	rest := output[start+len("/proxy/"):]
	slash := strings.Index(rest, "/")
	payloadSegment := rest[slash+1:]
	payloadSegment = strings.SplitN(payloadSegment, `"`, 2)[0]

	payload, err := base64.URLEncoding.DecodeString(payloadSegment)
	if err != nil {
		t.Fatalf("unable to decode rewritten payload: %v", err)
	}

	family, _ := DecodeSignedMediaURL(payload)
	if family != "ipv6" {
		t.Fatalf("expected the rewritten URL to carry the ipv6 family, got %q", family)
	}
}
