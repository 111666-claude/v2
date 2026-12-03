// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package subscription // import "miniflux.app/v2/internal/reader/subscription"

import (
	"bytes"
	"log/slog"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/reader/fetcher"
	"miniflux.app/v2/internal/reader/parser"
)

// defaultDiscoveryMaxBodySize bounds the number of bytes read while fetching
// the entry page or validating a discovered feed candidate when the global
// configuration is not initialized (for example in standalone unit tests). It
// matches the default value of HTTP_CLIENT_MAX_BODY_SIZE.
const defaultDiscoveryMaxBodySize int64 = 15 * 1024 * 1024

// candidateResult describes a candidate URL that passed feed validation.
type candidateResult struct {
	// URL is the effective address of the candidate after following redirects.
	URL string

	// Format is the feed format detected from the response body
	// (parser.FormatRSS, parser.FormatAtom or parser.FormatJSON).
	Format string
}

// validateFeedCandidate fetches a discovered candidate URL and verifies that
// its response body is a genuine, parseable RSS, Atom, RDF or JSON Feed
// document.
//
// The check is content based: the Content-Type header is never used to decide
// whether the candidate is a feed, so a valid feed served with a wrong or
// generic MIME type is kept. Soft 404 HTML pages, login pages and truncated
// feed documents fail the parser and are rejected.
//
// The request follows redirects using the same client rules as regular feed
// fetching; the returned URL is the final (effective) address. Any failure
// (network error, HTTP error status, oversized or empty body, non-feed or
// unparseable content) yields ok=false. Callers must skip only that candidate
// and continue with the other candidates found on the same page.
func (f *subscriptionFinder) validateFeedCandidate(candidateURL string) (candidateResult, bool) {
	// A finder built without a request builder only performs offline DOM
	// extraction (used by the parser-level unit tests); it cannot probe URLs.
	if f.requestBuilder == nil {
		return candidateResult{}, false
	}

	// Clone the builder so per-probe request options never mutate the finder's
	// shared builder. Redirects stay enabled: the final response is what gets
	// validated, matching the behavior of the actual subscription creation.
	responseHandler := fetcher.NewResponseHandler(f.requestBuilder.Clone().ExecuteRequest(candidateURL))
	defer responseHandler.Close()

	if localizedError := responseHandler.LocalizedError(); localizedError != nil {
		slog.Debug("Ignore invalid feed candidate during subscription discovery",
			slog.String("candidate_url", candidateURL),
			slog.Any("error", localizedError.Error()),
		)
		return candidateResult{}, false
	}

	responseBody, localizedError := responseHandler.ReadBody(discoveryMaxBodySize())
	if localizedError != nil {
		slog.Debug("Unable to read feed candidate response during subscription discovery",
			slog.String("candidate_url", candidateURL),
			slog.Any("error", localizedError.Error()),
		)
		return candidateResult{}, false
	}

	bodyReader := bytes.NewReader(responseBody)
	feedFormat, _ := parser.DetectFeedFormat(bodyReader)
	if feedFormat == parser.FormatUnknown {
		slog.Debug("Ignore candidate whose response body is not a feed document",
			slog.String("candidate_url", candidateURL),
			slog.String("content_type", responseHandler.ContentType()),
		)
		return candidateResult{}, false
	}

	// Run the same parser used when the user actually subscribes. The root
	// element sniff above would accept a truncated RSS/Atom/JSON document whose
	// opening tag is present; a full parse rejects incomplete or malformed
	// content here instead of failing after the candidate is selected.
	if _, err := parser.ParseFeed(responseHandler.EffectiveURL(), bytes.NewReader(responseBody)); err != nil {
		slog.Debug("Ignore candidate whose feed content cannot be parsed",
			slog.String("candidate_url", candidateURL),
			slog.String("detected_format", feedFormat),
			slog.Any("error", err),
		)
		return candidateResult{}, false
	}

	return candidateResult{
		URL:    responseHandler.EffectiveURL(),
		Format: feedFormat,
	}, true
}

// discoveryMaxBodySize returns the bounded body size used for discovery
// responses (the entry page and candidate probes). It reuses the regular feed
// fetch limit so a candidate accepted here is read with the same bound when
// the subscription is created.
func discoveryMaxBodySize() int64 {
	if config.Opts != nil {
		return config.Opts.HTTPClientMaxBodySize()
	}
	return defaultDiscoveryMaxBodySize
}
