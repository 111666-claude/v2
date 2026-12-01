// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package model // import "miniflux.app/v2/internal/model"

import (
	"errors"
	"strings"
	"time"
)

// API key permission scopes.
//
// The zero value of Scope is not stored: every row has an explicit scope.
// Keys created before scopes existed are migrated to APIKeyScopeReadWrite,
// so their behavior is unchanged.
const (
	// APIKeyScopeReadWrite grants the full account permissions, identical to
	// the historical API key behavior.
	APIKeyScopeReadWrite = "readwrite"

	// APIKeyScopeReadOnly grants read-only access: subscriptions,
	// categories and entries can be read, but no state, subscription,
	// account or API key can be modified.
	APIKeyScopeReadOnly = "readonly"
)

// ErrInvalidAPIKeyScope is returned when an API key creation request carries
// an unknown permission scope.
var ErrInvalidAPIKeyScope = errors.New("model: invalid API key scope")

// APIKey represents an application API key.
// We need to use a pointer for LastUsedAt,
// as the value obtained from the database might sometimes be nil.
type APIKey struct {
	ID          int64      `json:"id"`
	UserID      int64      `json:"user_id"`
	Token       string     `json:"token,omitempty"` // Only set by CreateAPIKey: the database keeps a SHA-256 digest.
	Description string     `json:"description"`
	Scope       string     `json:"scope"`
	LastUsedAt  *time.Time `json:"last_used_at"`
	CreatedAt   time.Time  `json:"created_at"`
}

// APIKeys represents a collection of API Key.
type APIKeys []APIKey

// APIKeyCreationRequest represents the request to create a new API Key.
// Scope is optional: an empty value (or any read-write alias) creates a
// full-access key, preserving the behavior of older clients.
type APIKeyCreationRequest struct {
	Description string `json:"description"`
	Scope       string `json:"scope"`
}

// NormalizeAPIKeyScope validates the scope provided by a client and returns
// its canonical stored value. Unknown values are rejected so that a typo or a
// forged scope can never silently widen a key's permissions.
func NormalizeAPIKeyScope(scope string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", APIKeyScopeReadWrite, "read-write", "read_write", "rw", "write", "full":
		return APIKeyScopeReadWrite, nil
	case APIKeyScopeReadOnly, "read-only", "read_only", "ro", "read":
		return APIKeyScopeReadOnly, nil
	default:
		return "", ErrInvalidAPIKeyScope
	}
}

// CanWrite reports whether the scope allows mutating the account data.
// Scopes other than the explicit read-only scope are treated as full access,
// which keeps legacy and unexpected values fail-open for authentication but
// the creation path only ever stores canonical values.
func (k *APIKey) CanWrite() bool {
	return k.Scope != APIKeyScopeReadOnly
}
