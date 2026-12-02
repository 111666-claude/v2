// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"testing"
	"time"
)

func TestEntryShareExpiration(t *testing.T) {
	now := time.Date(2026, time.December, 2, 12, 0, 0, 0, time.UTC)
	before := now.Add(-time.Second)
	at := now
	after := now.Add(time.Second)

	for _, test := range []struct {
		name      string
		shareCode string
		expiresAt *time.Time
		expired   bool
		shared    bool
	}{
		{name: "not shared", shareCode: "", expiresAt: nil, expired: false, shared: false},
		{name: "legacy link without expiration", shareCode: "code", expiresAt: nil, expired: false, shared: true},
		{name: "link expiring later", shareCode: "code", expiresAt: &after, expired: false, shared: true},
		{name: "link expiring at exactly now", shareCode: "code", expiresAt: &at, expired: true, shared: false},
		{name: "expired link", shareCode: "code", expiresAt: &before, expired: true, shared: false},
		{name: "expired timestamp without a code", shareCode: "", expiresAt: &before, expired: true, shared: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			entry := &Entry{ShareCode: test.shareCode, ShareExpiresAt: test.expiresAt}
			if got := entry.IsShareExpired(now); got != test.expired {
				t.Fatalf("IsShareExpired: got %t, want %t", got, test.expired)
			}
			if got := entry.IsShared(now); got != test.shared {
				t.Fatalf("IsShared: got %t, want %t", got, test.shared)
			}
		})
	}
}
