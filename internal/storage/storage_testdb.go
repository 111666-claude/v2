// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import "database/sql"

// TestDB exposes the underlying connection pool for integration tests that
// live in another package. Production code must not use this method; tests
// should access it through internal/storage/testexport to keep the intent
// explicit.
func (s *Storage) TestDB() *sql.DB {
	return s.db
}
