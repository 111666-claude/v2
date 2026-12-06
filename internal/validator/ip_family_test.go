// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package validator // import "miniflux.app/v2/internal/validator"

import (
	"testing"

	"miniflux.app/v2/internal/model"
)

func TestIsValidIPAddressFamily(t *testing.T) {
	scenarios := map[string]bool{
		"auto": true,
		"ipv4": true,
		"ipv6": true,
		"":     false, // the empty value is handled by callers before the check
		"IPv4": false,
		"ip":   false,
		"tcp4": false,
	}

	for value, expected := range scenarios {
		if got := IsValidIPAddressFamily(value); got != expected {
			t.Errorf("IsValidIPAddressFamily(%q) = %v, want %v", value, got, expected)
		}
	}
}

// TestValidateSubscriptionDiscoveryIPAddressFamily exercises the family check
// through a validation entry point that needs no database.
func TestValidateSubscriptionDiscoveryIPAddressFamily(t *testing.T) {
	for _, valid := range []string{"", "auto", "ipv4", "ipv6"} {
		request := &model.SubscriptionDiscoveryRequest{
			URL:             "http://example.test/feed.xml",
			IPAddressFamily: valid,
		}
		if err := ValidateSubscriptionDiscovery(request); err != nil {
			t.Errorf("family %q must be accepted, got %v", valid, err)
		}
	}

	for _, invalid := range []string{"ipx", "IPV4", "tcp4"} {
		request := &model.SubscriptionDiscoveryRequest{
			URL:             "http://example.test/feed.xml",
			IPAddressFamily: invalid,
		}
		if err := ValidateSubscriptionDiscovery(request); err == nil {
			t.Errorf("family %q must be rejected", invalid)
		}
	}
}

func TestValidateFeedModificationIPAddressFamily(t *testing.T) {
	valid := "ipv6"
	invalid := "ethernet"

	if err := ValidateFeedModification(nil, 1, 1, &model.FeedModificationRequest{IPAddressFamily: &valid}); err != nil {
		t.Fatalf("a valid family must be accepted: %v", err)
	}

	err := ValidateFeedModification(nil, 1, 1, &model.FeedModificationRequest{IPAddressFamily: &invalid})
	if err == nil {
		t.Fatal("an invalid family must be rejected")
	}
}
