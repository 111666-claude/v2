// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package model // import "miniflux.app/v2/internal/model"

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"golang.org/x/net/http/httpguts"
)

const (
	// MaxCustomHeaders is the maximum number of custom headers allowed per feed.
	MaxCustomHeaders = 20
	// MaxCustomHeaderNameLength bounds the length of a header name.
	MaxCustomHeaderNameLength = 256
	// MaxCustomHeaderValueLength bounds the length of a header value.
	MaxCustomHeaderValueLength = 4096

	// RedactedHeaderValue replaces sensitive header values in API responses and logs.
	RedactedHeaderValue = "<redacted>"
)

// CustomHeader is a single HTTP request header configured for a feed.
//
// The Value is a credential-like secret: it is sent on the feed's requests
// and persisted in the database, but it must never be returned verbatim by
// the API or written to logs.
type CustomHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// CustomHeaders is the ordered set of per-feed custom request headers.
type CustomHeaders []CustomHeader

// ParseCustomHeadersText parses a textual list of headers, one "Name: Value"
// pair per line (the same format used by the web UI textarea). Blank lines
// and lines starting with '#' are ignored. Names are canonicalized and
// duplicates are rejected.
func ParseCustomHeadersText(text string) (CustomHeaders, error) {
	headers := make(CustomHeaders, 0)
	seen := make(map[string]struct{})

	for lineNumber, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		name, value, found := strings.Cut(trimmed, ":")
		if !found {
			return nil, fmt.Errorf("custom headers: line %d is not a 'Name: Value' pair", lineNumber+1)
		}

		name = strings.TrimSpace(name)
		value = strings.TrimSpace(value)

		if err := ValidateCustomHeader(name, value); err != nil {
			return nil, fmt.Errorf("custom headers: line %d: %w", lineNumber+1, err)
		}

		canonicalName := http.CanonicalHeaderKey(name)
		if _, duplicated := seen[canonicalName]; duplicated {
			return nil, fmt.Errorf("custom headers: duplicate header %q", canonicalName)
		}
		seen[canonicalName] = struct{}{}

		headers = append(headers, CustomHeader{Name: canonicalName, Value: value})
		if len(headers) > MaxCustomHeaders {
			return nil, fmt.Errorf("custom headers: at most %d headers are allowed", MaxCustomHeaders)
		}
	}

	return headers, nil
}

// ValidateCustomHeader checks that a header name/value pair is safe to send
// and store. It rejects header injection (newlines/control characters) and
// headers managed by the HTTP client itself.
func ValidateCustomHeader(name, value string) error {
	if name == "" {
		return errors.New("header name must not be empty")
	}
	if len(name) > MaxCustomHeaderNameLength {
		return fmt.Errorf("header name %q is too long (max %d characters)", name, MaxCustomHeaderNameLength)
	}
	if !httpguts.ValidHeaderFieldName(name) {
		return fmt.Errorf("header name %q is not a valid HTTP header field name", name)
	}
	if len(value) > MaxCustomHeaderValueLength {
		return fmt.Errorf("header value for %q is too long (max %d characters)", name, MaxCustomHeaderValueLength)
	}
	if !httpguts.ValidHeaderFieldValue(value) {
		return fmt.Errorf("header value for %q contains invalid characters", name)
	}

	switch strings.ToLower(name) {
	case "host",
		"connection",
		"content-length",
		"transfer-encoding",
		"upgrade",
		"proxy-connection",
		"keep-alive",
		"te",
		"trailer",
		"expect":
		return fmt.Errorf("header %q is managed by the HTTP client and cannot be customized", http.CanonicalHeaderKey(name))
	}

	return nil
}

// NormalizeCustomHeaders validates and canonicalizes a structured header list.
func NormalizeCustomHeaders(headers CustomHeaders) (CustomHeaders, error) {
	normalized := make(CustomHeaders, 0, len(headers))
	seen := make(map[string]struct{})

	for _, header := range headers {
		if err := ValidateCustomHeader(header.Name, header.Value); err != nil {
			return nil, err
		}

		canonicalName := http.CanonicalHeaderKey(strings.TrimSpace(header.Name))
		if _, duplicated := seen[canonicalName]; duplicated {
			return nil, fmt.Errorf("custom headers: duplicate header %q", canonicalName)
		}
		seen[canonicalName] = struct{}{}

		normalized = append(normalized, CustomHeader{Name: canonicalName, Value: header.Value})
		if len(normalized) > MaxCustomHeaders {
			return nil, fmt.Errorf("custom headers: at most %d headers are allowed", MaxCustomHeaders)
		}
	}

	return normalized, nil
}

// Text renders the headers as a canonical "Name: Value" block suitable for
// the web UI textarea and for storage.
func (h CustomHeaders) Text() string {
	var builder strings.Builder
	for _, header := range h {
		builder.WriteString(header.Name)
		builder.WriteString(": ")
		builder.WriteString(header.Value)
		builder.WriteByte('\n')
	}
	return strings.TrimSuffix(builder.String(), "\n")
}

// HasSecretValues reports whether any configured header carries a value.
func (h CustomHeaders) HasSecretValues() bool {
	for _, header := range h {
		if header.Value != "" {
			return true
		}
	}
	return false
}

// MarshalJSON hides header values so that the generic API responses (feed
// lists, feed details, create/update responses) never leak configured
// secrets. Header names are preserved so clients can display the
// configuration.
func (h CustomHeaders) MarshalJSON() ([]byte, error) {
	type maskedCustomHeader struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}

	masked := make([]maskedCustomHeader, 0, len(h))
	for _, header := range h {
		masked = append(masked, maskedCustomHeader{Name: header.Name, Value: RedactedHeaderValue})
	}
	return json.Marshal(masked)
}

// UnmarshalJSON accepts every natural representation of per-feed headers:
//
//   - an array of objects: [{"name":"X-Service-Token","value":"secret"}]
//   - an object mapping names to values: {"X-Service-Token":"secret"}
//   - an array of "Name: Value" strings
//   - a raw "Name: Value\n..." text block (as submitted by the web UI)
func (h *CustomHeaders) UnmarshalJSON(data []byte) error {
	var pairs []CustomHeader
	if err := json.Unmarshal(data, &pairs); err == nil {
		normalized, normalizeErr := NormalizeCustomHeaders(CustomHeaders(pairs))
		if normalizeErr != nil {
			return normalizeErr
		}
		*h = normalized
		return nil
	}

	var object map[string]string
	if err := json.Unmarshal(data, &object); err == nil {
		names := make([]string, 0, len(object))
		for name := range object {
			names = append(names, name)
		}
		sort.Strings(names)

		pairs := make(CustomHeaders, 0, len(names))
		for _, name := range names {
			pairs = append(pairs, CustomHeader{Name: name, Value: object[name]})
		}

		normalized, normalizeErr := NormalizeCustomHeaders(pairs)
		if normalizeErr != nil {
			return normalizeErr
		}
		*h = normalized
		return nil
	}

	var lines []string
	if err := json.Unmarshal(data, &lines); err == nil {
		parsed, parseErr := ParseCustomHeadersText(strings.Join(lines, "\n"))
		if parseErr != nil {
			return parseErr
		}
		*h = parsed
		return nil
	}

	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		parsed, parseErr := ParseCustomHeadersText(text)
		if parseErr != nil {
			return parseErr
		}
		*h = parsed
		return nil
	}

	return errors.New(`custom_headers must be an array of {"name","value"} objects, a name/value object, or a "Name: Value" text`)
}

// Value implements driver.Valuer: headers are stored as their canonical
// "Name: Value" text block in a text column.
func (h CustomHeaders) Value() (driver.Value, error) {
	return h.Text(), nil
}

// Scan implements sql.Scanner.
func (h *CustomHeaders) Scan(source any) error {
	if source == nil {
		*h = nil
		return nil
	}

	var text string
	switch value := source.(type) {
	case string:
		text = value
	case []byte:
		text = string(value)
	default:
		return fmt.Errorf("cannot scan %T into model.CustomHeaders", source)
	}

	parsed, err := ParseCustomHeadersText(text)
	if err != nil {
		return fmt.Errorf("invalid stored custom headers: %w", err)
	}
	*h = parsed
	return nil
}
