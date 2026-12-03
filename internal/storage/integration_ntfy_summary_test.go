// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"testing"
)

// TestIntegrationNtfySummarySettingsRoundTrip verifies the user-level Ntfy
// summary window settings are persisted by the new migration columns and
// survive a full Integration()/UpdateIntegration() round trip (which exercises
// the positional SELECT scan and the $126/$127/$128 UPDATE mapping).
func TestIntegrationNtfySummarySettingsRoundTrip(t *testing.T) {
	db := openTestDatabase(t)
	store := NewStorage(db)
	userID := createTestUser(t, db)

	// Mirror the default integration row created when a user is created.
	if _, err := db.Exec(`INSERT INTO integrations (user_id) VALUES ($1)`, userID); err != nil {
		t.Fatal(err)
	}

	integration, err := store.Integration(userID)
	if err != nil {
		t.Fatal(err)
	}
	if integration.UserID != userID {
		t.Fatalf("Integration.UserID = %d, want %d", integration.UserID, userID)
	}
	if integration.NtfySummaryEnabled {
		t.Fatal("Ntfy summary should default to disabled")
	}
	if integration.NtfySummaryWindowMinutes != 0 {
		t.Fatalf("Ntfy summary window should default to 0, got %d", integration.NtfySummaryWindowMinutes)
	}

	integration.NtfyEnabled = true
	integration.NtfySummaryEnabled = true
	integration.NtfySummaryWindowMinutes = 20
	if err := store.UpdateIntegration(integration); err != nil {
		t.Fatal(err)
	}

	loaded, err := store.Integration(userID)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.NtfyEnabled {
		t.Error("NtfyEnabled should be persisted")
	}
	if !loaded.NtfySummaryEnabled {
		t.Error("NtfySummaryEnabled should be persisted as true")
	}
	if loaded.NtfySummaryWindowMinutes != 20 {
		t.Errorf("NtfySummaryWindowMinutes = %d, want 20", loaded.NtfySummaryWindowMinutes)
	}

	// Disabling the summary keeps the configured window value but turns the
	// feature off; the per-entry path is then used by the integration layer.
	loaded.NtfySummaryEnabled = false
	if err := store.UpdateIntegration(loaded); err != nil {
		t.Fatal(err)
	}
	again, err := store.Integration(userID)
	if err != nil {
		t.Fatal(err)
	}
	if again.NtfySummaryEnabled {
		t.Error("NtfySummaryEnabled should persist as false after update")
	}
	if again.NtfySummaryWindowMinutes != 20 {
		t.Errorf("NtfySummaryWindowMinutes should retain 20, got %d", again.NtfySummaryWindowMinutes)
	}
}
