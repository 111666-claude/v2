// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package model // import "miniflux.app/v2/internal/model"

import (
	"errors"
	"testing"
)

func TestNormalizeAPIKeyScope(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "empty defaults to readwrite", input: "", want: APIKeyScopeReadWrite},
		{name: "canonical readwrite", input: APIKeyScopeReadWrite, want: APIKeyScopeReadWrite},
		{name: "canonical readonly", input: APIKeyScopeReadOnly, want: APIKeyScopeReadOnly},
		{name: "hyphen readonly", input: "read-only", want: APIKeyScopeReadOnly},
		{name: "underscore readonly", input: "read_only", want: APIKeyScopeReadOnly},
		{name: "short ro", input: "ro", want: APIKeyScopeReadOnly},
		{name: "plain read", input: "read", want: APIKeyScopeReadOnly},
		{name: "uppercase and spaces", input: "  READ-ONLY  ", want: APIKeyScopeReadOnly},
		{name: "hyphen readwrite", input: "read-write", want: APIKeyScopeReadWrite},
		{name: "underscore readwrite", input: "read_write", want: APIKeyScopeReadWrite},
		{name: "short rw", input: "rw", want: APIKeyScopeReadWrite},
		{name: "full alias", input: "full", want: APIKeyScopeReadWrite},
		{name: "write alias", input: "write", want: APIKeyScopeReadWrite},
		{name: "unknown scope", input: "admin", wantErr: true},
		{name: "arbitrary value", input: "superuser", wantErr: true},
		{name: "partial match is rejected", input: "readonly-only", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeAPIKeyScope(tt.input)
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidAPIKeyScope) {
					t.Fatalf(`Expected ErrInvalidAPIKeyScope for %q, got %v`, tt.input, err)
				}
				return
			}
			if err != nil {
				t.Fatalf(`Unexpected error for %q: %v`, tt.input, err)
			}
			if got != tt.want {
				t.Fatalf(`NormalizeAPIKeyScope(%q) = %q, want %q`, tt.input, got, tt.want)
			}
		})
	}
}

func TestAPIKeyCanWrite(t *testing.T) {
	if (&APIKey{Scope: APIKeyScopeReadOnly}).CanWrite() {
		t.Fatal("A read-only key must not be able to write")
	}
	for _, scope := range []string{APIKeyScopeReadWrite, "", "unexpected"} {
		key := &APIKey{Scope: scope}
		if !key.CanWrite() {
			t.Fatalf(`Scope %q must keep write access`, scope)
		}
	}
}
