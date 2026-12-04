// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api // import "miniflux.app/v2/internal/api"

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// Unread aggregation feed constants.
//
// The endpoint is mounted behind the regular API authentication middleware, so
// every request is authenticated with an existing API credential (X-Auth-Token
// API key or HTTP Basic username/password). Authentication is checked against
// the database on every request: deleting an API key immediately revokes access
// and no credential or feed response is cached across users.
const (
	// unreadFeedDefaultLimit is the number of newest unread entries returned
	// when the client does not specify a limit.
	unreadFeedDefaultLimit = 100

	// unreadFeedMaxLimit is the hard upper bound for the page size. It matches
	// the global API entry limit so callers can never request an unbounded
	// result set.
	unreadFeedMaxLimit = model.MaxEntryLimit

	// unreadFeedCacheControl keeps personalized feeds out of shared caches and
	// forces private caches to revalidate with the ETag on every use. The ETag
	// is computed from the authenticated user's own unread set, so cached
	// representations can never be served to another account.
	unreadFeedCacheControl = "private, no-cache"
)

// unreadFeedHandler serves the content-negotiated RSS/Atom unread aggregation.
//
// Contract:
//
//	GET /v1/unread/feed[?format=rss|atom][&limit=N][&cursor=TOKEN][&feed_id=ID]
//
// The default format is RSS 2.0. The format can also be selected with the
// Accept header (application/atom+xml) or via the /v1/unread/rss and
// /v1/unread/atom aliases. The response contains at most limit newest unread
// entries across every subscription of the authenticated user, ordered by
// publication date descending with the entry id as a deterministic tiebreak.
// Reading the feed never changes entry status.
//
// Conditional requests are supported with a strong ETag (and Last-Modified):
// an unchanged representation answers 304 Not Modified without a body.
// Pagination uses an opaque keyset cursor over (published_at, id); the
// composite tiebreak prevents items from being skipped when publication
// timestamps are equal or when entries are marked read between pages.
func (h *handler) unreadFeedHandler(w http.ResponseWriter, r *http.Request) {
	h.serveUnreadFeed(w, r, "")
}

// unreadRSSFeedHandler is the RSS-only alias.
func (h *handler) unreadRSSFeedHandler(w http.ResponseWriter, r *http.Request) {
	h.serveUnreadFeed(w, r, unreadFeedFormatRSS)
}

// unreadAtomFeedHandler is the Atom-only alias.
func (h *handler) unreadAtomFeedHandler(w http.ResponseWriter, r *http.Request) {
	h.serveUnreadFeed(w, r, unreadFeedFormatAtom)
}

func (h *handler) serveUnreadFeed(w http.ResponseWriter, r *http.Request, forcedFormat unreadFeedFormat) {
	userID := request.UserID(r)

	format, err := resolveUnreadFeedFormat(r, forcedFormat)
	if err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}

	limit := request.QueryIntParam(r, "limit", unreadFeedDefaultLimit)
	if limit < 1 || limit > unreadFeedMaxLimit {
		response.JSONBadRequest(w, r, fmt.Errorf("invalid limit parameter: must be between 1 and %d", unreadFeedMaxLimit))
		return
	}

	var cursor *unreadFeedCursor
	if token := strings.TrimSpace(r.URL.Query().Get("cursor")); token != "" {
		decoded, err := decodeUnreadFeedCursor(token)
		if err != nil {
			response.JSONBadRequest(w, r, err)
			return
		}
		cursor = &decoded
	}

	feedID := request.QueryInt64Param(r, "feed_id", 0)
	if feedID > 0 {
		exists, err := h.store.FeedExists(userID, feedID)
		if err != nil {
			response.JSONServerError(w, r, err)
			return
		}
		if !exists {
			response.JSONBadRequest(w, r, errors.New("invalid feed ID"))
			return
		}
	}

	user, err := h.store.UserByID(userID)
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}
	if user == nil {
		// The authentication middleware already resolved the user; a missing
		// user here means the account was removed between auth and handling.
		response.JSONUnauthorized(w, r)
		return
	}

	// Aggregate validator state for the whole scoped unread collection. It is
	// user-scoped by construction and gives the feed document a deterministic
	// build time.
	state, err := h.store.UnreadFeedState(userID, feedID)
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}

	// Fetch one extra row to detect whether another page exists without a
	// separate count query. The cursor condition uses the composite keyset.
	builder := h.store.NewEntryQueryBuilder(userID).
		WithStatuses(model.EntryStatusUnread).
		WithSorting(model.DefaultSortingOrder, "desc").
		WithSorting("id", "desc").
		WithFeedID(feedID).
		WithEnclosures().
		WithLimitAndMaximum(limit+1, unreadFeedMaxLimit+1)

	if cursor != nil {
		builder.BeforePublishedCursor(cursor.PublishedAt, cursor.EntryID)
	}

	entries, err := builder.GetEntries()
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}

	hasNext := len(entries) > limit
	if hasNext {
		entries = entries[:limit]
	}

	cursorToken := strings.TrimSpace(r.URL.Query().Get("cursor"))
	etag := computeUnreadFeedETag(userID, format, limit, cursorToken, state, entries)

	lastModified := state.LatestChangedAt
	if unreadFeedETagMatches(r, etag) || (!hasIfNoneMatch(r) && unreadFeedModifiedSince(r, lastModified)) {
		writeUnreadFeedNotModified(w, r, etag, lastModified)
		return
	}

	origin := requestOrigin(r)
	selfURL := origin + r.URL.Path
	if r.URL.RawQuery != "" {
		selfURL += "?" + r.URL.RawQuery
	}

	nextURL := ""
	if hasNext && len(entries) > 0 {
		lastEntry := entries[len(entries)-1]
		nextCursor := encodeUnreadFeedCursor(unreadFeedCursor{
			PublishedAt: lastEntry.Date,
			EntryID:     lastEntry.ID,
		})
		query := r.URL.Query()
		query.Set("cursor", nextCursor)
		nextURL = origin + r.URL.Path + "?" + query.Encode()
	}

	document := unreadFeedDocument{
		format:    format,
		user:      user,
		entries:   entries,
		origin:    origin,
		selfURL:   selfURL,
		nextURL:   nextURL,
		updatedAt: state.LatestChangedAt,
	}

	body, contentType, err := renderUnreadFeed(document)
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}

	responder := response.NewBuilder(w, r).
		WithHeader("Content-Type", contentType).
		WithHeader("ETag", etag).
		WithHeader("Cache-Control", unreadFeedCacheControl).
		WithBodyAsBytes(body)
	if !lastModified.IsZero() {
		responder.WithHeader("Last-Modified", lastModified.UTC().Format(http.TimeFormat))
	}
	responder.Write()
}

func writeUnreadFeedNotModified(w http.ResponseWriter, r *http.Request, etag string, lastModified time.Time) {
	builder := response.NewBuilder(w, r).
		WithStatus(http.StatusNotModified).
		WithHeader("ETag", etag).
		WithHeader("Cache-Control", unreadFeedCacheControl)
	if !lastModified.IsZero() {
		builder.WithHeader("Last-Modified", lastModified.UTC().Format(http.TimeFormat))
	}
	builder.Write()
}

// computeUnreadFeedETag builds a strong validator over the request identity and
// the rendered page. The user id is mixed into the digest explicitly so the
// validator namespace is per account even though the URL is shared.
func computeUnreadFeedETag(userID int64, format unreadFeedFormat, limit int, cursorToken string, state *storage.UnreadFeedState, entries model.Entries) string {
	hash := sha256.New()
	fmt.Fprintf(hash, "miniflux-unread-feed\x00version=1\x00user=%d\x00format=%s\x00limit=%d\x00cursor=%s\x00count=%d\x00latest=%d\x00",
		userID, format, limit, cursorToken, state.Count, state.LatestChangedAt.UTC().UnixNano())

	for _, entry := range entries {
		fmt.Fprintf(hash, "%d:%d:%s:%s:%d:%d:%d\x00",
			entry.ID,
			entry.FeedID,
			entry.Status,
			entry.Hash,
			entry.Date.UTC().UnixNano(),
			entry.ChangedAt.UTC().UnixNano(),
			len(entry.Content),
		)
	}

	digest := hash.Sum(nil)
	return `"` + hex.EncodeToString(digest[:16]) + `"`
}

// unreadFeedETagMatches implements strong/weak comparison for the
// If-None-Match header, including comma-separated validator lists and "*".
func unreadFeedETagMatches(r *http.Request, etag string) bool {
	headerValue := strings.TrimSpace(r.Header.Get("If-None-Match"))
	if headerValue == "" {
		return false
	}
	if headerValue == "*" {
		return true
	}

	current := strings.TrimPrefix(etag, "W/")
	for _, candidate := range strings.Split(headerValue, ",") {
		candidate = strings.TrimSpace(candidate)
		candidate = strings.TrimPrefix(candidate, "W/")
		if candidate == current {
			return true
		}
	}
	return false
}

func hasIfNoneMatch(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get("If-None-Match")) != ""
}

// unreadFeedModifiedSince handles If-Modified-Since as a fallback when no
// ETag-based conditional header is present. HTTP dates have one-second
// resolution, so the validator timestamp is truncated to seconds.
func unreadFeedModifiedSince(r *http.Request, lastModified time.Time) bool {
	headerValue := strings.TrimSpace(r.Header.Get("If-Modified-Since"))
	if headerValue == "" || lastModified.IsZero() {
		return false
	}

	modifiedSince, err := http.ParseTime(headerValue)
	if err != nil {
		return false
	}

	return !lastModified.Truncate(time.Second).After(modifiedSince)
}

// resolveUnreadFeedFormat chooses RSS or Atom from the explicit forced alias,
// the format query parameter, or content negotiation. RSS is the default so a
// generic RSS reader gets a valid RSS 2.0 document without any parameters.
func resolveUnreadFeedFormat(r *http.Request, forced unreadFeedFormat) (unreadFeedFormat, error) {
	if forced != "" {
		return forced, nil
	}

	if raw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format"))); raw != "" {
		switch raw {
		case "rss", "rss2", "rss+xml", "xml":
			return unreadFeedFormatRSS, nil
		case "atom", "atom1", "atom+xml":
			return unreadFeedFormatAtom, nil
		default:
			return "", fmt.Errorf("invalid format %q: supported values are \"rss\" and \"atom\"", raw)
		}
	}

	if preferred := preferredFeedFormatFromAccept(r.Header.Get("Accept")); preferred != "" {
		return preferred, nil
	}

	return unreadFeedFormatRSS, nil
}

// preferredFeedFormatFromAccept performs a small q-value aware selection among
// the two feed media types. It returns "" when the Accept header does not
// explicitly mention either feed type, leaving the default to RSS.
func preferredFeedFormatFromAccept(accept string) unreadFeedFormat {
	if strings.TrimSpace(accept) == "" {
		return ""
	}

	bestFormat := ""
	bestQ := -1.0

	for _, part := range strings.Split(accept, ",") {
		segment := strings.TrimSpace(part)
		if segment == "" {
			continue
		}

		mediaType := segment
		quality := 1.0
		if semicolon := strings.IndexByte(segment, ';'); semicolon >= 0 {
			mediaType = strings.TrimSpace(segment[:semicolon])
			for _, parameter := range strings.Split(segment[semicolon+1:], ";") {
				parameter = strings.TrimSpace(parameter)
				if strings.HasPrefix(strings.ToLower(parameter), "q=") {
					if value, err := strconv.ParseFloat(strings.TrimSpace(parameter[2:]), 64); err == nil {
						quality = value
					}
				}
			}
		}

		var format unreadFeedFormat
		switch strings.ToLower(mediaType) {
		case "application/rss+xml", "text/rss+xml":
			format = unreadFeedFormatRSS
		case "application/atom+xml", "text/atom+xml":
			format = unreadFeedFormatAtom
		default:
			continue
		}

		if quality > bestQ {
			bestQ = quality
			bestFormat = string(format)
		}
	}

	return unreadFeedFormat(bestFormat)
}

// requestOrigin reconstructs the absolute origin of the request, honoring the
// X-Forwarded-Proto header set by a trusted reverse proxy.
func requestOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}

	if forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); forwarded != "" {
		if comma := strings.IndexByte(forwarded, ','); comma >= 0 {
			forwarded = strings.TrimSpace(forwarded[:comma])
		}
		if forwarded == "https" || forwarded == "http" {
			scheme = forwarded
		}
	}

	host := strings.TrimSpace(r.Host)
	if host == "" {
		host = "localhost"
	}

	return scheme + "://" + host
}

// unreadFeedCursor is the opaque keyset position of a page boundary.
type unreadFeedCursor struct {
	PublishedAt time.Time
	EntryID     int64
}

// encodeUnreadFeedCursor serializes the boundary as unpadded base64url of
// "<published_at_unix_microseconds>.<entry_id>". The token is opaque to
// clients and stable for a given entry.
func encodeUnreadFeedCursor(cursor unreadFeedCursor) string {
	raw := fmt.Sprintf("%d.%d", cursor.PublishedAt.UTC().UnixMicro(), cursor.EntryID)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// decodeUnreadFeedCursor parses a cursor produced by encodeUnreadFeedCursor.
func decodeUnreadFeedCursor(token string) (unreadFeedCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		// Be tolerant of clients that keep standard base64 padding.
		if padded, padErr := base64.URLEncoding.DecodeString(token); padErr == nil {
			raw = padded
		} else {
			return unreadFeedCursor{}, errors.New("invalid cursor parameter")
		}
	}

	parts := strings.Split(string(raw), ".")
	if len(parts) != 2 {
		return unreadFeedCursor{}, errors.New("invalid cursor parameter")
	}

	microseconds, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || microseconds <= 0 {
		return unreadFeedCursor{}, errors.New("invalid cursor parameter")
	}

	entryID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || entryID <= 0 {
		return unreadFeedCursor{}, errors.New("invalid cursor parameter")
	}

	return unreadFeedCursor{
		PublishedAt: time.UnixMicro(microseconds).UTC(),
		EntryID:     entryID,
	}, nil
}
