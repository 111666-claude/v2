// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"bytes"
	"database/sql"
	"encoding/hex"
	"strings"
	"testing"

	"miniflux.app/v2/internal/crypto"
	"miniflux.app/v2/internal/model"
)

func TestCreateAPIKeyStoresOnlyTheTokenHash(t *testing.T) {
	db := openTestDatabase(t)
	store := NewStorage(db)
	userID := createTestUser(t, db)

	apiKey, err := store.CreateAPIKey(userID, "Test", model.APIKeyScopeReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	if len(apiKey.Token) != 64 {
		t.Fatalf(`Expected a 64-character token, got %q`, apiKey.Token)
	}
	if apiKey.Scope != model.APIKeyScopeReadWrite {
		t.Fatalf(`Expected the created key to carry the read-write scope, got %q`, apiKey.Scope)
	}

	var storedRow string
	var storedHash []byte
	var storedScope string
	if err := db.QueryRow(`SELECT row_to_json(api_keys)::text, token_hash, scope FROM api_keys WHERE id=$1`, apiKey.ID).Scan(&storedRow, &storedHash, &storedScope); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(storedRow, apiKey.Token) {
		t.Errorf(`The api_keys row contains the plaintext token: %s`, storedRow)
	}
	if !bytes.Equal(storedHash, crypto.HashToken(apiKey.Token)) {
		t.Errorf(`Expected the SHA-256 digest of the token to be stored`)
	}
	if storedScope != model.APIKeyScopeReadWrite {
		t.Errorf(`Expected the stored scope to be %q, got %q`, model.APIKeyScopeReadWrite, storedScope)
	}

	user, scope, err := store.UserByAPIKey(apiKey.Token)
	if err != nil {
		t.Fatal(err)
	}
	if user == nil || user.ID != userID {
		t.Fatalf(`Expected the token to authenticate user %d, got %+v`, userID, user)
	}
	if scope != model.APIKeyScopeReadWrite {
		t.Fatalf(`Expected the authentication lookup to return scope %q, got %q`, model.APIKeyScopeReadWrite, scope)
	}

	// The stored digest must not be usable as an API key.
	if user, scope, err := store.UserByAPIKey(hex.EncodeToString(storedHash)); err != nil || user != nil || scope != "" {
		t.Errorf(`Expected no user and no scope for the stored digest, got user=%+v scope=%q (error: %v)`, user, scope, err)
	}

	apiKeys, err := store.APIKeys(userID)
	if err != nil {
		t.Fatal(err)
	}
	if len(apiKeys) != 1 || apiKeys[0].Token != "" {
		t.Errorf(`Expected one API key without its token, got %+v`, apiKeys)
	}
	if apiKeys[0].Scope != model.APIKeyScopeReadWrite {
		t.Errorf(`Expected the listed key to expose its scope, got %+v`, apiKeys[0])
	}
}

func TestCreateReadOnlyAPIKeyPersistsScope(t *testing.T) {
	db := openTestDatabase(t)
	store := NewStorage(db)
	userID := createTestUser(t, db)

	apiKey, err := store.CreateAPIKey(userID, "Read-only", model.APIKeyScopeReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	if apiKey.Scope != model.APIKeyScopeReadOnly {
		t.Fatalf(`Expected the read-only scope to be returned, got %q`, apiKey.Scope)
	}

	user, scope, err := store.UserByAPIKey(apiKey.Token)
	if err != nil {
		t.Fatal(err)
	}
	if user == nil || user.ID != userID {
		t.Fatalf(`Expected the read-only token to authenticate user %d, got %+v`, userID, user)
	}
	if scope != model.APIKeyScopeReadOnly {
		t.Fatalf(`Expected scope %q, got %q`, model.APIKeyScopeReadOnly, scope)
	}

	apiKeys, err := store.APIKeys(userID)
	if err != nil {
		t.Fatal(err)
	}
	if len(apiKeys) != 1 || apiKeys[0].Scope != model.APIKeyScopeReadOnly {
		t.Fatalf(`Expected the listed key to be read-only, got %+v`, apiKeys)
	}
}

// TestLegacyAPIKeysDefaultToReadWrite covers rows inserted before the scope
// column existed: the migration default must keep their full access.
func TestLegacyAPIKeysDefaultToReadWrite(t *testing.T) {
	db := openTestDatabase(t)
	store := NewStorage(db)
	userID := createTestUser(t, db)

	legacyToken := crypto.GenerateRandomStringHex(32)
	if _, err := db.Exec(
		`INSERT INTO api_keys (user_id, token_hash, description) VALUES ($1, sha256(convert_to($2, 'UTF8')), 'Legacy')`,
		userID, legacyToken,
	); err != nil {
		t.Fatal(err)
	}

	user, scope, err := store.UserByAPIKey(legacyToken)
	if err != nil {
		t.Fatal(err)
	}
	if user == nil || user.ID != userID {
		t.Fatalf(`Expected the legacy token to authenticate user %d, got %+v`, userID, user)
	}
	if scope != model.APIKeyScopeReadWrite {
		t.Fatalf(`Expected a legacy key to keep the read-write scope, got %q`, scope)
	}
}

func TestUserByAPIKeyFindsKeysHashedByTheMigration(t *testing.T) {
	db := openTestDatabase(t)
	store := NewStorage(db)
	userID := createTestUser(t, db)

	// The migration hashes existing tokens in SQL; the digest must match the one computed in Go.
	legacyToken := crypto.GenerateRandomStringHex(32)
	if _, err := db.Exec(
		`INSERT INTO api_keys (user_id, token_hash, description) VALUES ($1, sha256(convert_to($2, 'UTF8')), 'Legacy')`,
		userID, legacyToken,
	); err != nil {
		t.Fatal(err)
	}

	user, scope, err := store.UserByAPIKey(legacyToken)
	if err != nil {
		t.Fatal(err)
	}
	if user == nil || user.ID != userID {
		t.Fatalf(`Expected the migrated token to authenticate user %d, got %+v`, userID, user)
	}
	if scope != model.APIKeyScopeReadWrite {
		t.Fatalf(`Expected the migrated legacy key to keep full access, got scope %q`, scope)
	}

	if err := store.SetAPIKeyUsedTimestamp(userID, legacyToken); err != nil {
		t.Fatal(err)
	}
	var lastUsedAtIsSet bool
	if err := db.QueryRow(`SELECT last_used_at IS NOT NULL FROM api_keys WHERE user_id=$1`, userID).Scan(&lastUsedAtIsSet); err != nil {
		t.Fatal(err)
	}
	if !lastUsedAtIsSet {
		t.Errorf(`Expected SetAPIKeyUsedTimestamp to update last_used_at`)
	}
}

func createTestUser(t *testing.T, db *sql.DB) int64 {
	t.Helper()

	var userID int64
	username := "storage_test_user_" + crypto.GenerateRandomStringHex(10)
	if err := db.QueryRow(`INSERT INTO users (username) VALUES ($1) RETURNING id`, username).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(`DELETE FROM users WHERE id=$1`, userID); err != nil {
			t.Errorf(`Unable to remove user %d: %v`, userID, err)
		}
	})
	return userID
}
