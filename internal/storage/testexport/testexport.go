// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package testexport exposes selected storage internals for integration
// tests living in other packages (for example internal/manifest). No
// production code imports this package.
package testexport // import "miniflux.app/v2/internal/storage/testexport"

import (
	"database/sql"

	"miniflux.app/v2/internal/storage"
)

// DB returns the underlying connection pool of the given storage.
func DB(store *storage.Storage) *sql.DB {
	return store.TestDB()
}
