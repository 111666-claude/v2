// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package manifest

import (
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"testing"

	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
	"miniflux.app/v2/internal/storage/testexport"
)

const skipSyncIntegrationTestsMessage = `Set TEST_DATABASE_URL to a PostgreSQL database to run the manifest sync integration tests`

func openSyncTestDatabase(t *testing.T) *storage.Storage {
	t.Helper()

	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip(skipSyncIntegrationTestsMessage)
	}

	db, err := sql.Open("postgres", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	if err := db.Ping(); err != nil {
		t.Fatalf("unable to reach the integration test database: %v", err)
	}
	return storage.NewStorage(db)
}

func createSyncTestUser(t *testing.T, store *storage.Storage, username string) *model.User {
	t.Helper()
	user, err := store.CreateUser(&model.UserCreationRequest{
		Username: username,
		Password: "test-password",
	})
	if err != nil {
		t.Fatalf("unable to create user %q: %v", username, err)
	}
	t.Cleanup(func() {
		// Users cascade to categories, feeds and managed state rows.
		_ = store.RemoveUser(user.ID)
	})
	return user
}

func countRows(t *testing.T, store *storage.Storage, query string, args ...any) int {
	t.Helper()
	var count int
	if err := testexport.DB(store).QueryRow(query, args...).Scan(&count); err != nil {
		t.Fatalf("unable to count rows: %v", err)
	}
	return count
}

// injectFeedWriteFailure installs a trigger that raises an exception once at
// least two feeds exist for the user, emulating a mid-flight database
// failure inside the sync transaction.
func injectFeedWriteFailure(t *testing.T, store *storage.Storage, userID int64) func() {
	t.Helper()

	db := testexport.DB(store)
	triggerName := "test_manifest_sync_failure_trigger"
	functionName := "test_manifest_sync_failure_function"

	createFunction := `
		CREATE OR REPLACE FUNCTION ` + functionName + `() RETURNS trigger AS $$
		BEGIN
			IF NEW.user_id = ` + strconv.FormatInt(userID, 10) + `
				AND (SELECT count(*) FROM feeds WHERE user_id = NEW.user_id) >= 2 THEN
				RAISE EXCEPTION 'injected manifest sync failure';
			END IF;
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql
	`
	createTrigger := `
		CREATE TRIGGER ` + triggerName + ` BEFORE INSERT ON feeds
			FOR EACH ROW EXECUTE FUNCTION ` + functionName + `()
	`
	if _, err := db.Exec(createFunction); err != nil {
		t.Fatalf("unable to install failure function: %v", err)
	}
	if _, err := db.Exec(createTrigger); err != nil {
		t.Fatalf("unable to install failure trigger: %v", err)
	}

	return func() {
		if _, err := db.Exec(fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON feeds`, triggerName)); err != nil {
			t.Logf("unable to drop failure trigger: %v", err)
		}
		if _, err := db.Exec(fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, functionName)); err != nil {
			t.Logf("unable to drop failure function: %v", err)
		}
	}
}
