// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mediaproxy // import "miniflux.app/v2/internal/mediaproxy"

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"

	"miniflux.app/v2/internal/config"
)

// Address families that can be encoded in a signed proxy URL. The empty value
// means the automatic dual-stack default and keeps the historical URL format.
const (
	ipFamilyPrefixIPv4 = "ipv4:"
	ipFamilyPrefixIPv6 = "ipv6:"
)

func ProxifyRelativeURL(mediaURL string) string {
	return ProxifyRelativeURLWithIPAddressFamily(mediaURL, "")
}

func ProxifyAbsoluteURL(mediaURL string) string {
	return ProxifyAbsoluteURLWithIPAddressFamily(mediaURL, "")
}

// ProxifyRelativeURLWithIPAddressFamily builds a signed relative proxy URL
// that also records the address family of the feed the media belongs to.
//
// The family is prefixed to the HMAC-signed payload, so it cannot be altered
// without invalidating the digest, and the media proxy endpoint can enforce
// it without looking up the feed again. An automatic selection produces the
// exact same URL as before, keeping every previously generated link valid.
func ProxifyRelativeURLWithIPAddressFamily(mediaURL, ipAddressFamily string) string {
	if mediaURL == "" {
		return ""
	}

	if customProxyURL := config.Opts.MediaCustomProxyURL(); customProxyURL != nil {
		return proxifyURLWithCustomProxy(mediaURL, customProxyURL)
	}

	mediaURLBytes := signedMediaURLBytes(mediaURL, ipAddressFamily)

	mac := hmac.New(sha256.New, config.Opts.MediaProxyPrivateKey())
	mac.Write(mediaURLBytes)
	digest := mac.Sum(nil)

	// Preserve the configured base path so proxied URLs still work when Miniflux is served from a subfolder.
	return fmt.Sprintf("%s/proxy/%s/%s", config.Opts.BasePath(), base64.URLEncoding.EncodeToString(digest), base64.URLEncoding.EncodeToString(mediaURLBytes))
}

func ProxifyAbsoluteURLWithIPAddressFamily(mediaURL, ipAddressFamily string) string {
	if mediaURL == "" {
		return ""
	}

	if customProxyURL := config.Opts.MediaCustomProxyURL(); customProxyURL != nil {
		return proxifyURLWithCustomProxy(mediaURL, customProxyURL)
	}

	// Note that the proxyified URL is relative to the root URL.
	proxifiedUrl := ProxifyRelativeURLWithIPAddressFamily(mediaURL, ipAddressFamily)
	absoluteURL, err := url.JoinPath(config.Opts.RootURL(), proxifiedUrl)
	if err != nil {
		return mediaURL
	}

	return absoluteURL
}

// DecodeSignedMediaURL splits a signed payload into its address family and
// original media URL. Payloads without a family prefix are historical links
// in automatic mode. The HMAC is verified by the caller before this function.
func DecodeSignedMediaURL(decodedPayload []byte) (ipAddressFamily, mediaURL string) {
	payload := string(decodedPayload)

	switch {
	case strings.HasPrefix(payload, ipFamilyPrefixIPv4):
		return "ipv4", strings.TrimPrefix(payload, ipFamilyPrefixIPv4)
	case strings.HasPrefix(payload, ipFamilyPrefixIPv6):
		return "ipv6", strings.TrimPrefix(payload, ipFamilyPrefixIPv6)
	default:
		return "", payload
	}
}

// signedMediaURLBytes prefixes the family selector to the media URL. The
// prefix is part of the signed content, so swapping it also breaks the digest.
func signedMediaURLBytes(mediaURL, ipAddressFamily string) []byte {
	switch ipAddressFamily {
	case "ipv4":
		return []byte(ipFamilyPrefixIPv4 + mediaURL)
	case "ipv6":
		return []byte(ipFamilyPrefixIPv6 + mediaURL)
	default:
		return []byte(mediaURL)
	}
}

func proxifyURLWithCustomProxy(mediaURL string, customProxyURL *url.URL) string {
	if customProxyURL == nil {
		return mediaURL
	}

	absoluteURL := customProxyURL.JoinPath(base64.URLEncoding.EncodeToString([]byte(mediaURL)))
	return absoluteURL.String()
}
