// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package config

import "testing"

func TestSubscriptionManifestOptionParsing(t *testing.T) {
	configParser := NewConfigParser()

	if configParser.options.SubscriptionManifestPath() != "" {
		t.Fatal("Expected SUBSCRIPTION_MANIFEST_PATH to be empty by default")
	}
	if configParser.options.SubscriptionManifestSecretsFile() != "" {
		t.Fatal("Expected SUBSCRIPTION_MANIFEST_SECRETS_FILE to be empty by default")
	}
	if configParser.options.SubscriptionManifestSyncOnStart() {
		t.Fatal("Expected SUBSCRIPTION_MANIFEST_SYNC_ON_START to be disabled by default")
	}

	if err := configParser.parseLines([]string{
		"SUBSCRIPTION_MANIFEST_PATH=/etc/miniflux/manifest.json",
		"SUBSCRIPTION_MANIFEST_SECRETS_FILE=/run/secrets/feed-credentials.json",
		"SUBSCRIPTION_MANIFEST_SYNC_ON_START=1",
	}); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if got := configParser.options.SubscriptionManifestPath(); got != "/etc/miniflux/manifest.json" {
		t.Fatalf("Unexpected manifest path: %q", got)
	}
	if got := configParser.options.SubscriptionManifestSecretsFile(); got != "/run/secrets/feed-credentials.json" {
		t.Fatalf("Unexpected secrets file path: %q", got)
	}
	if !configParser.options.SubscriptionManifestSyncOnStart() {
		t.Fatal("Expected startup sync to be enabled")
	}
}
