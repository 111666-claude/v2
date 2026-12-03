// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package httpaction implements a user-managed generic HTTP send action:
// it delivers a restricted representation of an entry (its ID, its link, or
// a JSON digest) to a user-configured HTTP endpoint, using either GET or
// POST. It never sends entry content, user credentials, or entries that
// belong to another user, blocks requests to private networks (including
// through redirects), and tags every delivery with a stable idempotency key
// so that retries never cause silent duplicate deliveries.
package httpaction // import "miniflux.app/v2/internal/integration/httpaction"

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/http/client"
	"miniflux.app/v2/internal/model"
)

const (
	// MethodGet sends the payload as URL query parameters.
	MethodGet = http.MethodGet
	// MethodPost sends the payload as a JSON request body.
	MethodPost = http.MethodPost

	// PayloadEntryID sends only the entry ID.
	PayloadEntryID = "entry_id"
	// PayloadLink sends only the entry URL.
	PayloadLink = "link"
	// PayloadJSON sends a JSON digest of the entry.
	PayloadJSON = "json"

	requestTimeout  = 10 * time.Second
	maxAttempts     = 2
	maxRedirects    = 5
	maxResponseBody = 4 << 10
)

// ErrCrossUserEntry is returned when the entry does not belong to the user
// who configured the action. The denial is recorded in the audit log.
var ErrCrossUserEntry = errors.New("httpaction: entry belongs to another user")

// EntryDigest is the restricted JSON representation of an entry sent with
// the "json" payload mode. It deliberately excludes the entry content and
// any user or integration credential.
type EntryDigest struct {
	EntryID     int64    `json:"entry_id"`
	Title       string   `json:"title"`
	URL         string   `json:"url"`
	Author      string   `json:"author,omitempty"`
	PublishedAt string   `json:"published_at"`
	Tags        []string `json:"tags,omitempty"`
}

type Client struct {
	endpoint string
	method   string
	payload  string
}

func NewClient(endpoint, method, payload string) *Client {
	return &Client{endpoint: endpoint, method: method, payload: payload}
}

// SendEntry delivers the entry to the configured endpoint. It returns an
// error when the entry belongs to another user, when the endpoint is
// invalid or unreachable, or when the endpoint answers with an error
// status code.
func (c *Client) SendEntry(entry *model.Entry, userID int64) error {
	if entry == nil {
		return errors.New("httpaction: missing entry")
	}

	// Defense in depth: never deliver an entry that does not belong to the
	// user who configured this action, even if the caller fetched it
	// without an ownership scope.
	if entry.UserID != userID {
		recordCrossUserDenial(userID, entry.ID, entry.UserID)
		return ErrCrossUserEntry
	}

	targetURL, err := validateTargetURL(c.endpoint)
	if err != nil {
		return err
	}

	payloadValues, requestBody, err := c.buildPayload(entry)
	if err != nil {
		return err
	}

	// The idempotency key is deterministic for a given (user, entry) pair:
	// retries of this delivery and repeated saves of the same entry carry
	// the same key, allowing the receiving endpoint to deduplicate.
	idempotencyKey := idempotencyKey(userID, entry.ID)

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		statusCode, sendErr := c.deliver(targetURL, payloadValues, requestBody, idempotencyKey)
		recordDelivery(userID, entry.ID, idempotencyKey, c.method, redactedURL(targetURL), payloadForAudit(c.method, payloadValues, requestBody), statusCode, attempt, sendErr)

		if sendErr == nil && statusCode < 400 {
			return nil
		}

		if sendErr != nil {
			lastErr = sendErr
			if isTimeout(sendErr) {
				// A timeout is ambiguous: the endpoint may have received and
				// processed the request. Surface it instead of staying silent.
				slog.Warn("HTTP action delivery status unknown after timeout; the endpoint may have received the request",
					slog.Int64("user_id", userID),
					slog.Int64("entry_id", entry.ID),
					slog.String("idempotency_key", idempotencyKey),
					slog.Int("attempt", attempt),
				)
			}
		} else {
			lastErr = fmt.Errorf("httpaction: endpoint returned status code %d", statusCode)
			if statusCode < 500 {
				// A 4xx response will not change on retry.
				break
			}
		}
	}

	return lastErr
}

// deliver executes a single HTTP attempt and returns the response status
// code. Network and policy errors are returned as sendErr.
func (c *Client) deliver(targetURL *url.URL, payloadValues url.Values, requestBody []byte, idempotencyKey string) (int, error) {
	requestURL := *targetURL
	var body io.Reader

	if c.method == MethodGet {
		query := requestURL.Query()
		for key, values := range payloadValues {
			for _, value := range values {
				query.Add(key, value)
			}
		}
		requestURL.RawQuery = query.Encode()
	} else {
		body = bytes.NewReader(requestBody)
	}

	req, err := http.NewRequest(c.method, requestURL.String(), body)
	if err != nil {
		return 0, fmt.Errorf("httpaction: unable to create request: %w", err)
	}
	req.Header.Set("User-Agent", "Miniflux")
	req.Header.Set("Idempotency-Key", idempotencyKey)
	if c.method == MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}

	httpClient := client.NewClientWithOptions(client.Options{
		Timeout:              requestTimeout,
		BlockPrivateNetworks: !config.Opts.IntegrationAllowPrivateNetworks(),
	})
	// The transport already rejects connections to non-public IPs on every
	// dial, which covers redirected requests; this policy additionally
	// restricts the redirect chain itself.
	httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return errors.New("httpaction: too many redirects")
		}
		if _, err := validateTargetURL(req.URL.String()); err != nil {
			return err
		}
		return nil
	}

	response, err := httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("httpaction: unable to send request: %w", client.RedactURLInError(err))
	}
	defer response.Body.Close()
	io.Copy(io.Discard, io.LimitReader(response.Body, maxResponseBody))

	return response.StatusCode, nil
}

// buildPayload encodes the restricted entry representation for the
// configured payload mode. It returns the query values for GET requests
// and the JSON body for POST requests.
func (c *Client) buildPayload(entry *model.Entry) (url.Values, []byte, error) {
	switch c.payload {
	case PayloadEntryID:
		if c.method == MethodGet {
			return url.Values{"entry_id": {strconv.FormatInt(entry.ID, 10)}}, nil, nil
		}
		body, err := json.Marshal(map[string]int64{"entry_id": entry.ID})
		return nil, body, err
	case PayloadLink:
		if c.method == MethodGet {
			return url.Values{"url": {entry.URL}}, nil, nil
		}
		body, err := json.Marshal(map[string]string{"url": entry.URL})
		return nil, body, err
	case PayloadJSON:
		digest := &EntryDigest{
			EntryID:     entry.ID,
			Title:       entry.Title,
			URL:         entry.URL,
			Author:      entry.Author,
			PublishedAt: entry.Date.UTC().Format(time.RFC3339),
			Tags:        entry.Tags,
		}
		body, err := json.Marshal(digest)
		if err != nil {
			return nil, nil, fmt.Errorf("httpaction: unable to encode entry digest: %w", err)
		}
		if c.method == MethodGet {
			return url.Values{"entry": {string(body)}}, nil, nil
		}
		return nil, body, nil
	default:
		return nil, nil, fmt.Errorf("httpaction: unsupported payload mode %q", c.payload)
	}
}

// validateTargetURL ensures the endpoint is an absolute HTTP(S) URL without
// embedded credentials, so that no login credentials are ever sent out and
// error messages never leak any.
func validateTargetURL(rawURL string) (*url.URL, error) {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("httpaction: invalid endpoint URL: %w", err)
	}
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return nil, fmt.Errorf("httpaction: unsupported endpoint URL scheme %q", parsedURL.Scheme)
	}
	if parsedURL.Host == "" {
		return nil, errors.New("httpaction: endpoint URL has no host")
	}
	if parsedURL.User != nil {
		return nil, errors.New("httpaction: endpoint URL must not embed credentials")
	}
	return parsedURL, nil
}

func idempotencyKey(userID, entryID int64) string {
	sum := sha256.Sum256([]byte("miniflux-http-action:" + strconv.FormatInt(userID, 10) + ":" + strconv.FormatInt(entryID, 10)))
	return hex.EncodeToString(sum[:])
}

// redactedURL keeps only the scheme and host of the endpoint for logging:
// the path and query may embed a user-managed token.
func redactedURL(parsedURL *url.URL) string {
	return parsedURL.Scheme + "://" + parsedURL.Host
}

// payloadForAudit returns the exact payload sent on the wire: the request
// body for POST, or the added query parameters for GET.
func payloadForAudit(method string, payloadValues url.Values, requestBody []byte) string {
	if method == MethodGet {
		return payloadValues.Encode()
	}
	return string(requestBody)
}

func isTimeout(err error) bool {
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}
	return false
}
