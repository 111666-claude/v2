// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage // import "miniflux.app/v2/internal/storage"

import (
	"fmt"
	"slices"
)

// DefaultFeedRetentionBatchSize is the maximum number of entries removed in a
// single retention cleanup statement when the caller does not provide a batch
// size. The scheduler reuses the global archive batch size instead.
const DefaultFeedRetentionBatchSize = 10000

// CleanupFeedRetention removes one batch of the oldest read, unstarred
// articles of a feed that exceed its keep_articles retention cap.
//
// Articles are ordered from oldest to newest by (published_at, id); the id
// tie-break makes the order deterministic when several articles share the same
// publication date. The cutoff is the key of the K-th newest article (K being
// keepArticles): only rows strictly older than that cutoff are considered part
// of the excess beyond the cap. Among those excess rows, only entries with
// status "read" and starred = false are deleted; unread and starred entries
// are always preserved.
//
// The whole operation runs in a single SQL statement: candidate rows are
// locked with FOR UPDATE SKIP LOCKED so a concurrent feed refresh or cleanup
// cannot race with the deletion, and the deleted hashes are recorded in
// entry_tombstones so a later refresh does not re-ingest them. The statement
// is scoped to a single feed_id, so it can never touch another feed or user.
//
// It returns the number of rows deleted in this batch (at most batchSize).
// Callers that want to drain a large backlog repeat the call until the returned
// count is smaller than batchSize.
func (s *Storage) CleanupFeedRetention(feedID, keepArticles, batchSize int64) (int64, error) {
	if feedID <= 0 || keepArticles <= 0 || batchSize <= 0 {
		return 0, nil
	}

	// The K-th newest article sits at offset K-1 in a newest-first ordering.
	cutoffOffset := keepArticles - 1

	query := `
		WITH cutoff AS (
			SELECT
				published_at AS cutoff_published_at,
				id AS cutoff_id
			FROM
				entries
			WHERE
				feed_id = $1
			ORDER BY
				published_at DESC,
				id DESC
			OFFSET $2
			LIMIT 1
		), to_delete AS (
			SELECT
				e.id,
				e.feed_id,
				e.hash
			FROM
				entries e
			CROSS JOIN cutoff c
			WHERE
				e.feed_id = $1 AND
				e.status = 'read' AND
				e.starred IS FALSE AND
				(e.published_at, e.id) < (c.cutoff_published_at, c.cutoff_id)
			ORDER BY
				e.published_at ASC,
				e.id ASC
			FOR UPDATE OF e SKIP LOCKED
			LIMIT $3
		), deleted AS (
			DELETE FROM entries
			USING to_delete
			WHERE entries.id = to_delete.id
			RETURNING entries.feed_id, entries.hash
		)
		INSERT INTO entry_tombstones (feed_id, hash)
		SELECT feed_id, hash FROM deleted WHERE hash <> ''
		ON CONFLICT (feed_id, hash) DO NOTHING
	`

	result, err := s.db.Exec(query, feedID, cutoffOffset, batchSize)
	if err != nil {
		return 0, fmt.Errorf(`store: unable to cleanup retention limit for feed #%d: %v`, feedID, err)
	}

	count, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf(`store: unable to get the number of retention-cleaned rows for feed #%d: %v`, feedID, err)
	}

	return count, nil
}

// FeedRetentionLimit returns the configured keep_articles cap for the given
// feed. A zero value means count-based retention is disabled for that feed.
func (s *Storage) FeedRetentionLimit(feedID int64) (int, error) {
	var keepArticles int
	err := s.db.QueryRow(`SELECT keep_articles FROM feeds WHERE id = $1`, feedID).Scan(&keepArticles)
	if err != nil {
		return 0, fmt.Errorf(`store: unable to fetch retention limit for feed #%d: %v`, feedID, err)
	}
	return keepArticles, nil
}

// FeedsWithRetentionLimit returns the IDs and keep_articles caps of every feed
// for which the count-based retention cleanup is enabled (keep_articles > 0),
// ordered by feed ID for deterministic processing.
func (s *Storage) FeedsWithRetentionLimit() (map[int64]int, error) {
	rows, err := s.db.Query(`SELECT id, keep_articles FROM feeds WHERE keep_articles > 0 ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf(`store: unable to list feeds with a retention limit: %v`, err)
	}
	defer rows.Close()

	limits := make(map[int64]int)
	for rows.Next() {
		var feedID int64
		var keepArticles int
		if err := rows.Scan(&feedID, &keepArticles); err != nil {
			return nil, fmt.Errorf(`store: unable to scan feed retention limit row: %v`, err)
		}
		limits[feedID] = keepArticles
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(`store: unable to iterate feeds with a retention limit: %v`, err)
	}

	return limits, nil
}

// CleanupFeedsByArticleLimit runs the per-feed count-based retention cleanup
// for every feed configured with a positive keep_articles value. Each feed is
// drained in batches of batchSize so a feed with a large backlog never issues
// one oversized delete. It returns the total number of entries removed.
func (s *Storage) CleanupFeedsByArticleLimit(batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = DefaultFeedRetentionBatchSize
	}

	limits, err := s.FeedsWithRetentionLimit()
	if err != nil {
		return 0, err
	}

	feedIDs := make([]int64, 0, len(limits))
	for feedID := range limits {
		feedIDs = append(feedIDs, feedID)
	}
	slices.Sort(feedIDs)

	var totalRemoved int64
	for _, feedID := range feedIDs {
		keepArticles := limits[feedID]
		for {
			deleted, err := s.CleanupFeedRetention(feedID, int64(keepArticles), int64(batchSize))
			if err != nil {
				return totalRemoved, err
			}

			totalRemoved += deleted
			if deleted < int64(batchSize) {
				break
			}
		}
	}

	return totalRemoved, nil
}
