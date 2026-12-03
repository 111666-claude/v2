// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage // import "miniflux.app/v2/internal/storage"

import (
	"database/sql"
	"fmt"
)

// ManagedCategoryState is the stored desired state of a managed category.
type ManagedCategoryState struct {
	ID                 int64
	UserID             int64
	ManifestTitle      string
	DesiredFingerprint string
}

// ManagedFeedState is the stored desired state of a managed feed.
type ManagedFeedState struct {
	ID                 int64
	UserID             int64
	NormalizedFeedURL  string
	DesiredFingerprint string
}

// ManagedCategoryStateByUser returns all managed category states for the
// given user, keyed by category ID.
func (s *Storage) ManagedCategoryStateByUser(userID int64) (map[int64]*ManagedCategoryState, error) {
	query := `SELECT id, user_id, manifest_title, desired_fingerprint FROM managed_categories WHERE user_id = $1`
	rows, err := s.db.Query(query, userID)
	if err != nil {
		return nil, fmt.Errorf("store: unable to fetch managed category states: %w", err)
	}
	defer rows.Close()

	states := make(map[int64]*ManagedCategoryState)
	for rows.Next() {
		state := new(ManagedCategoryState)
		if err := rows.Scan(&state.ID, &state.UserID, &state.ManifestTitle, &state.DesiredFingerprint); err != nil {
			return nil, fmt.Errorf("store: unable to scan managed category state: %w", err)
		}
		states[state.ID] = state
	}
	return states, rows.Err()
}

// ManagedFeedStateByUser returns all managed feed states for the given user,
// keyed by normalized feed URL.
func (s *Storage) ManagedFeedStateByUser(userID int64) (map[string]*ManagedFeedState, error) {
	query := `SELECT id, user_id, normalized_feed_url, desired_fingerprint FROM managed_feeds WHERE user_id = $1`
	rows, err := s.db.Query(query, userID)
	if err != nil {
		return nil, fmt.Errorf("store: unable to fetch managed feed states: %w", err)
	}
	defer rows.Close()

	states := make(map[string]*ManagedFeedState)
	for rows.Next() {
		state := new(ManagedFeedState)
		if err := rows.Scan(&state.ID, &state.UserID, &state.NormalizedFeedURL, &state.DesiredFingerprint); err != nil {
			return nil, fmt.Errorf("store: unable to scan managed feed state: %w", err)
		}
		states[state.NormalizedFeedURL] = state
	}
	return states, rows.Err()
}

// UpsertManagedCategoryState records the desired fingerprint applied to a
// managed category.
func (s *Storage) UpsertManagedCategoryState(tx *sql.Tx, categoryID, userID int64, manifestTitle, fingerprint string) error {
	query := `
		INSERT INTO managed_categories
			(id, user_id, manifest_title, desired_fingerprint, applied_at)
		VALUES
			($1, $2, $3, $4, now())
		ON CONFLICT (id) DO UPDATE SET
			manifest_title = EXCLUDED.manifest_title,
			desired_fingerprint = EXCLUDED.desired_fingerprint,
			applied_at = now()
	`
	if _, err := tx.Exec(query, categoryID, userID, manifestTitle, fingerprint); err != nil {
		return fmt.Errorf("store: unable to upsert managed category state: %w", err)
	}
	return nil
}

// UpsertManagedFeedState records the desired fingerprint applied to a
// managed feed, keyed by its normalized URL.
func (s *Storage) UpsertManagedFeedState(tx *sql.Tx, feedID, userID int64, normalizedFeedURL, fingerprint string) error {
	query := `
		INSERT INTO managed_feeds
			(id, user_id, normalized_feed_url, desired_fingerprint, applied_at)
		VALUES
			($1, $2, $3, $4, now())
		ON CONFLICT (id) DO UPDATE SET
			normalized_feed_url = EXCLUDED.normalized_feed_url,
			desired_fingerprint = EXCLUDED.desired_fingerprint,
			applied_at = now()
	`
	if _, err := tx.Exec(query, feedID, userID, normalizedFeedURL, fingerprint); err != nil {
		return fmt.Errorf("store: unable to upsert managed feed state: %w", err)
	}
	return nil
}

// DeleteManagedCategoryState stops tracking a managed category. The
// category row itself is never deleted by the manifest sync.
func (s *Storage) DeleteManagedCategoryState(tx *sql.Tx, categoryID int64) error {
	if _, err := tx.Exec(`DELETE FROM managed_categories WHERE id = $1`, categoryID); err != nil {
		return fmt.Errorf("store: unable to delete managed category state: %w", err)
	}
	return nil
}

// DeleteManagedFeedState stops tracking a managed feed. The feed row itself
// is never deleted by the manifest sync.
func (s *Storage) DeleteManagedFeedState(tx *sql.Tx, feedID int64) error {
	if _, err := tx.Exec(`DELETE FROM managed_feeds WHERE id = $1`, feedID); err != nil {
		return fmt.Errorf("store: unable to delete managed feed state: %w", err)
	}
	return nil
}
