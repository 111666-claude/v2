// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseCustomHeadersText(t *testing.T) {
	text := "# a comment\n\nX-Service-Token: secret-token\nx-custom:  value with spaces  \n"
	headers, err := ParseCustomHeadersText(text)
	if err != nil {
		t.Fatalf("ParseCustomHeadersText returned error: %v", err)
	}

	if len(headers) != 2 {
		t.Fatalf("Expected 2 headers, got %d: %#v", len(headers), headers)
	}

	if headers[0].Name != "X-Service-Token" || headers[0].Value != "secret-token" {
		t.Errorf("Unexpected first header: %#v", headers[0])
	}
	// Names are canonicalized and values trimmed.
	if headers[1].Name != "X-Custom" || headers[1].Value != "value with spaces" {
		t.Errorf("Unexpected second header: %#v", headers[1])
	}

	if got := headers.Text(); !strings.Contains(got, "X-Service-Token: secret-token") {
		t.Errorf("Text() should round-trip the header, got %q", got)
	}
}

func TestParseCustomHeadersTextInvalid(t *testing.T) {
	tests := []struct {
		name string
		text string
	}{
		{"missing colon", "X-Service-Token secret"},
		{"empty name", ": value"},
		{"bad name", "Bad Name: value"},
		{"control char in value", "X-Evil: value\x00bad"},
		{"duplicate", "X-Token: one\nx-token: two"},
		{"managed host header", "Host: example.com"},
		{"managed connection header", "Connection: keep-alive"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseCustomHeadersText(tt.text); err == nil {
				t.Fatalf("Expected parse error for %q", tt.text)
			}
		})
	}
}

func TestParseCustomHeadersTextTooMany(t *testing.T) {
	var builder strings.Builder
	for i := 0; i < MaxCustomHeaders+1; i++ {
		builder.WriteString("X-Header-")
		builder.WriteString(string(rune('a' + i%26)))
		builder.WriteString(": value\n")
	}
	if _, err := ParseCustomHeadersText(builder.String()); err == nil {
		t.Fatal("Expected error when exceeding the header limit")
	}
}

func TestCustomHeadersUnmarshalJSONShapes(t *testing.T) {
	tests := []struct {
		name string
		json string
		want CustomHeaders
	}{
		{
			name: "array of objects",
			json: `[{"name":"X-Service-Token","value":"tok-1"}]`,
			want: CustomHeaders{{Name: "X-Service-Token", Value: "tok-1"}},
		},
		{
			name: "object map",
			json: `{"X-Service-Token":"tok-2","X-Other":"v"}`,
			want: CustomHeaders{
				{Name: "X-Other", Value: "v"},
				{Name: "X-Service-Token", Value: "tok-2"},
			},
		},
		{
			name: "array of text lines",
			json: `["X-Service-Token: tok-3"]`,
			want: CustomHeaders{{Name: "X-Service-Token", Value: "tok-3"}},
		},
		{
			name: "raw text block",
			json: `"X-Service-Token: tok-4\nX-Other: v4"`,
			want: CustomHeaders{
				{Name: "X-Service-Token", Value: "tok-4"},
				{Name: "X-Other", Value: "v4"},
			},
		},
		{
			name: "null",
			json: `null`,
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got CustomHeaders
			if err := json.Unmarshal([]byte(tt.json), &got); err != nil {
				t.Fatalf("UnmarshalJSON error: %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("Expected %d headers, got %d: %#v", len(tt.want), len(got), got)
			}
			for i := range tt.want {
				if got[i].Name != tt.want[i].Name || got[i].Value != tt.want[i].Value {
					t.Errorf("Header %d mismatch: got %#v want %#v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestCustomHeadersUnmarshalJSONRejectsInjection(t *testing.T) {
	var headers CustomHeaders
	err := json.Unmarshal([]byte(`[{"name":"X-Evil","value":"a\nX-Injected: b"}]`), &headers)
	if err == nil {
		t.Fatal("Expected validation error for header value with newline")
	}
}

func TestCustomHeadersMarshalJSONMasksValues(t *testing.T) {
	headers := CustomHeaders{
		{Name: "X-Service-Token", Value: "super-secret-token"},
		{Name: "X-Public", Value: "public-value"},
	}

	encoded, err := json.Marshal(headers)
	if err != nil {
		t.Fatalf("MarshalJSON error: %v", err)
	}

	body := string(encoded)
	if strings.Contains(body, "super-secret-token") || strings.Contains(body, "public-value") {
		t.Errorf("Marshaled JSON leaked header values: %s", body)
	}
	if !strings.Contains(body, "X-Service-Token") {
		t.Errorf("Marshaled JSON should keep header names, got %s", body)
	}

	var decoded []map[string]string
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Masked JSON should be valid: %v", err)
	}
	if decoded[0]["value"] != RedactedHeaderValue || decoded[1]["value"] != RedactedHeaderValue {
		t.Errorf("Expected all values masked as %q, got %#v", RedactedHeaderValue, decoded)
	}
}

func TestFeedJSONMasksCustomHeaderValues(t *testing.T) {
	feed := Feed{
		ID:      1,
		FeedURL: "http://example.invalid/feed",
		CustomHeaders: CustomHeaders{
			{Name: "X-Service-Token", Value: "feed-secret"},
		},
	}

	encoded, err := json.Marshal(feed)
	if err != nil {
		t.Fatalf("json.Marshal(Feed) error: %v", err)
	}
	if strings.Contains(string(encoded), "feed-secret") {
		t.Fatalf("Feed JSON leaked custom header value: %s", encoded)
	}
	if !strings.Contains(string(encoded), `"custom_headers"`) {
		t.Errorf("Feed JSON should include custom_headers field: %s", encoded)
	}
}

func TestCustomHeadersSQLValueScanRoundTrip(t *testing.T) {
	original := CustomHeaders{{Name: "X-Service-Token", Value: "db-secret"}, {Name: "X-Other", Value: "v"}}

	value, err := original.Value()
	if err != nil {
		t.Fatalf("Value() error: %v", err)
	}
	text, ok := value.(string)
	if !ok {
		t.Fatalf("Expected string driver value, got %T", value)
	}
	if !strings.Contains(text, "X-Service-Token: db-secret") {
		t.Errorf("Unexpected stored text: %q", text)
	}

	var scanned CustomHeaders
	if err := scanned.Scan([]byte(text)); err != nil {
		t.Fatalf("Scan([]byte) error: %v", err)
	}
	if len(scanned) != 2 || scanned[0].Value != "db-secret" {
		t.Errorf("Scan round-trip mismatch: %#v", scanned)
	}

	var scannedString CustomHeaders
	if err := scannedString.Scan(text); err != nil {
		t.Fatalf("Scan(string) error: %v", err)
	}
	if scannedString[0].Name != "X-Service-Token" {
		t.Errorf("Scan(string) mismatch: %#v", scannedString)
	}

	var nilHeaders CustomHeaders
	if err := nilHeaders.Scan(nil); err != nil {
		t.Fatalf("Scan(nil) error: %v", err)
	}
	if nilHeaders != nil {
		t.Errorf("Expected nil headers after Scan(nil), got %#v", nilHeaders)
	}
}

func TestCustomHeadersPatchSemantics(t *testing.T) {
	feed := &Feed{CustomHeaders: CustomHeaders{{Name: "X-Token", Value: "old"}}}

	// A nil pointer means "field not provided": existing headers stay.
	modification := FeedModificationRequest{}
	modification.Patch(feed)
	if len(feed.CustomHeaders) != 1 || feed.CustomHeaders[0].Value != "old" {
		t.Errorf("Nil CustomHeaders pointer must not change existing headers, got %#v", feed.CustomHeaders)
	}

	// A non-nil pointer (even empty) replaces the whole set.
	empty := CustomHeaders{}
	modification = FeedModificationRequest{CustomHeaders: &empty}
	modification.Patch(feed)
	if len(feed.CustomHeaders) != 0 {
		t.Errorf("Empty CustomHeaders pointer should clear headers, got %#v", feed.CustomHeaders)
	}

	replacement := CustomHeaders{{Name: "X-Token", Value: "new"}}
	modification = FeedModificationRequest{CustomHeaders: &replacement}
	modification.Patch(feed)
	if len(feed.CustomHeaders) != 1 || feed.CustomHeaders[0].Value != "new" {
		t.Errorf("Expected replacement headers, got %#v", feed.CustomHeaders)
	}
}

func TestFeedCreationRequestEffectiveCustomHeadersAliases(t *testing.T) {
	canonical := CustomHeaders{{Name: "X-Canonical", Value: "1"}}
	alias := CustomHeaders{{Name: "X-Alias", Value: "2"}}

	// Canonical field wins when present.
	req := FeedCreationRequest{CustomHeaders: canonical, Headers: alias}
	if got := req.EffectiveCustomHeaders(); len(got) != 1 || got[0].Name != "X-Canonical" {
		t.Errorf("Canonical field should win, got %#v", got)
	}

	// Each alias is accepted as a fallback.
	for _, tc := range []struct {
		name string
		req  FeedCreationRequest
		want string
	}{
		{"headers", FeedCreationRequest{Headers: alias}, "X-Alias"},
		{"request_headers", FeedCreationRequest{RequestHeaders: alias}, "X-Alias"},
		{"http_headers", FeedCreationRequest{HTTPHeaders: alias}, "X-Alias"},
		{"none", FeedCreationRequest{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.req.EffectiveCustomHeaders()
			if tc.want == "" {
				if got != nil {
					t.Errorf("Expected nil headers, got %#v", got)
				}
				return
			}
			if len(got) != 1 || got[0].Name != tc.want {
				t.Errorf("Expected alias %q, got %#v", tc.want, got)
			}
		})
	}
}

func TestFeedModificationRequestEffectiveCustomHeadersAliases(t *testing.T) {
	canonical := CustomHeaders{{Name: "X-Canonical", Value: "1"}}
	alias := CustomHeaders{{Name: "X-Alias", Value: "2"}}

	mod := FeedModificationRequest{CustomHeaders: &canonical, Headers: &alias}
	if got := mod.EffectiveCustomHeaders(); got == nil || (*got)[0].Name != "X-Canonical" {
		t.Errorf("Canonical pointer should win, got %#v", got)
	}

	mod = FeedModificationRequest{RequestHeaders: &alias}
	if got := mod.EffectiveCustomHeaders(); got == nil || (*got)[0].Name != "X-Alias" {
		t.Errorf("request_headers alias should be used, got %#v", got)
	}

	mod = FeedModificationRequest{}
	if got := mod.EffectiveCustomHeaders(); got != nil {
		t.Errorf("Expected nil when no header field is provided, got %#v", got)
	}
}

func TestSubscriptionDiscoveryEffectiveCustomHeadersAliases(t *testing.T) {
	req := SubscriptionDiscoveryRequest{HTTPHeaders: CustomHeaders{{Name: "X-Service-Token", Value: "alias"}}}
	got := req.EffectiveCustomHeaders()
	if len(got) != 1 || got[0].Value != "alias" {
		t.Errorf("http_headers alias should be used for discovery, got %#v", got)
	}
}
