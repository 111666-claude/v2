// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"database/sql"
	"os"
	"testing"
	"time"

	"miniflux.app/v2/internal/crypto"
	"miniflux.app/v2/internal/model"
)

func newTOTPStorageTestStore(t *testing.T) (*Storage, int64) {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("Set TEST_DATABASE_URL to a migrated PostgreSQL database to run storage integration tests")
	}

	db, err := sql.Open("postgres", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	store := NewStorage(db)
	username := "totp_storage_" + crypto.GenerateRandomStringHex(8)
	user, err := store.CreateUser(&model.UserCreationRequest{
		Username: username,
		Password: "totp-storage-test-password",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.RemoveUser(user.ID) })

	return store, user.ID
}

const testTOTPSecret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"

func TestTOTPSecretLifecycleAndFailureLockout(t *testing.T) {
	store, userID := newTOTPStorageTestStore(t)

	if err := store.SetUserTOTPSecret(userID, testTOTPSecret); err != nil {
		t.Fatal(err)
	}

	user, err := store.UserByID(userID)
	if err != nil {
		t.Fatal(err)
	}
	if !user.TOTPEnabled || user.TOTPSecret != testTOTPSecret {
		t.Fatalf("TOTP secret not persisted: enabled=%v secret=%q", user.TOTPEnabled, user.TOTPSecret)
	}
	if user.TOTPLastCounter != 0 {
		t.Fatalf("Fresh enrollment must start the replay counter at 0, got %d", user.TOTPLastCounter)
	}

	// Four failures stay below the threshold and do not lock.
	for i := 1; i < 5; i++ {
		count, lockedUntil, err := store.RecordTOTPFailure(userID, 5, 15*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if count != i {
			t.Fatalf("failure count = %d, want %d", count, i)
		}
		if lockedUntil != nil {
			t.Fatalf("attempt %d should not lock yet", i)
		}
	}

	// The fifth failure arms the lockout.
	count, lockedUntil, err := store.RecordTOTPFailure(userID, 5, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if count != 5 || lockedUntil == nil || !lockedUntil.After(time.Now()) {
		t.Fatalf("5th failure should lock the account, count=%d locked=%v", count, lockedUntil)
	}

	user, err = store.UserByID(userID)
	if err != nil {
		t.Fatal(err)
	}
	if user.TOTPLockedUntil == nil || user.TOTPFailedAttempts != 5 {
		t.Fatalf("Lock state not reflected on user: attempts=%d locked=%v", user.TOTPFailedAttempts, user.TOTPLockedUntil)
	}

	// A successful login counter confirmation clears failures and advances
	// the replay counter atomically.
	confirmed, err := store.ConfirmUserTOTPLogin(userID, 12345)
	if err != nil {
		t.Fatal(err)
	}
	if !confirmed {
		t.Fatal("First counter confirmation should affect one row")
	}

	user, err = store.UserByID(userID)
	if err != nil {
		t.Fatal(err)
	}
	if user.TOTPLastCounter != 12345 || user.TOTPFailedAttempts != 0 || user.TOTPLockedUntil != nil {
		t.Fatalf("Successful confirmation should reset lock state and set counter, got counter=%d attempts=%d locked=%v",
			user.TOTPLastCounter, user.TOTPFailedAttempts, user.TOTPLockedUntil)
	}

	// Replaying the same counter is rejected by the conditional UPDATE.
	confirmed, err = store.ConfirmUserTOTPLogin(userID, 12345)
	if err != nil {
		t.Fatal(err)
	}
	if confirmed {
		t.Fatal("Confirming an already consumed counter must return false (replay)")
	}

	// Admin reset wipes every TOTP state column.
	if err := store.ClearUserTOTPSecret(userID); err != nil {
		t.Fatal(err)
	}
	user, err = store.UserByID(userID)
	if err != nil {
		t.Fatal(err)
	}
	if user.TOTPEnabled || user.TOTPSecret != "" || user.TOTPLastCounter != 0 ||
		user.TOTPFailedAttempts != 0 || user.TOTPLockedUntil != nil {
		t.Fatalf("ClearUserTOTPSecret should reset all TOTP state: %+v", user)
	}
}
