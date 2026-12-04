// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage // import "miniflux.app/v2/internal/storage"

import (
	"fmt"
	"time"

	"miniflux.app/v2/internal/model"
)

// UnreadFeedState is the aggregate state of the unread entries backing the
// authenticated RSS/Atom aggregation endpoint. It is scoped to a single user
// (and optionally a single feed) so the validator computed from it can never
// be shared between accounts.
type UnreadFeedState struct {
	// Count is the total number of unread entries matching the scope, ignoring
	// the page limit and cursor.
	Count int

	// LatestChangedAt is the most recent change timestamp among the matching
	// unread entries. It gives the feed document a deterministic build time and
	// a Last-Modified validator.
	LatestChangedAt time.Time
}

// UnreadFeedState returns the current unread count and latest change timestamp
// for the given user. When feedID is positive, the scope is restricted to that
// subscription; the feed ownership is checked by the caller through the same
// user-scoped query builder.
func (s *Storage) UnreadFeedState(userID, feedID int64) (*UnreadFeedState, error) {
	query := `
		SELECT
			count(*),
			COALESCE(max(e.changed_at), timestamp with time zone '1970-01-01 00:00:00+00')
		FROM
			entries e
		WHERE
			e.user_id = $1
			AND e.status = $2
	`
	args := []any{userID, model.EntryStatusUnread}

	if feedID > 0 {
		query += ` AND e.feed_id = $3`
		args = append(args, feedID)
	}

	var state UnreadFeedState
	if err := s.db.QueryRow(query, args...).Scan(&state.Count, &state.LatestChangedAt); err != nil {
		return nil, fmt.Errorf("store: unable to get unread feed state: %v", err)
	}

	return &state, nil
}
