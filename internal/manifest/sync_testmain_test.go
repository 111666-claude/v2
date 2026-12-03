// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package manifest

import (
	"database/sql"
	"fmt"
	"os"
	"testing"

	"miniflux.app/v2/internal/database"
)

// TestMain migrates the integration test database to the latest schema
// before running the sync tests. It mirrors the TestMain setup used by the
// storage package so both packages share the same TEST_DATABASE_URL
// convention.
func TestMain(m *testing.M) {
	if databaseURL := os.Getenv("TEST_DATABASE_URL"); databaseURL != "" {
		db, err := sql.Open("postgres", databaseURL)
		if err != nil {
			fmt.Fprintf(os.Stderr, "unable to open the integration test database: %v\n", err)
			os.Exit(1)
		}
		if err := database.Migrate(db); err != nil {
			fmt.Fprintf(os.Stderr, "unable to migrate the integration test database: %v\n", err)
			os.Exit(1)
		}
		db.Close()
	}

	os.Exit(m.Run())
}
