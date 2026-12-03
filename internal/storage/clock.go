// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage // import "miniflux.app/v2/internal/storage"

import "time"

// nowFunc returns the transaction time used for the changed_at and
// content_changed_at columns. Production code always uses the wall clock;
// tests swap it for a fixed clock so that version advancement can be asserted
// deterministically.
var nowFunc = time.Now

// currentTime is the single entry point for timestamps persisted on entries.
func currentTime() time.Time {
	return nowFunc().UTC()
}
