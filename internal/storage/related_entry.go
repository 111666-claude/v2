// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage // import "miniflux.app/v2/internal/storage"

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"

	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/related"
)

// RelatedEntries returns up to limit entries owned by userID that are most
// related to the entry identified by entryID.
//
// Ranking is performed by related.Rank on deterministic title/tag similarity
// plus publication-time decay, with an ascending ID tiebreak. The source entry
// must exist and belong to userID; when it does not, the returned entries are
// nil and the handler maps that to 404.
//
// The candidate scan is bounded: only id, title, tags and published_at are
// read from a LIMIT related.CandidateLimit query prefiltered on the source
// terms, so entry content is never scanned for every subscription. The final
// result rows are hydrated through the user-scoped entry query builder.
func (s *Storage) RelatedEntries(userID, entryID int64, limit int) (model.Entries, error) {
	if limit <= 0 {
		limit = related.DefaultLimit
	}
	if limit > related.MaxLimit {
		limit = related.MaxLimit
	}

	source, err := s.getRelatedSource(userID, entryID)
	if err != nil {
		return nil, err
	}
	if source == nil {
		return nil, nil
	}

	candidates, err := s.fetchRelatedCandidates(userID, entryID, source)
	if err != nil {
		return nil, err
	}

	ranked := related.Rank(*source, candidates, time.Now().UTC())
	if len(ranked) == 0 {
		return model.Entries{}, nil
	}

	if len(ranked) > limit {
		ranked = ranked[:limit]
	}

	ids := make([]int64, 0, len(ranked))
	for _, result := range ranked {
		ids = append(ids, result.ID)
	}

	entries, err := s.NewEntryQueryBuilder(userID).
		WithEntryIDs(ids...).
		WithEnclosures().
		GetEntries()
	if err != nil {
		return nil, fmt.Errorf("store: unable to get related entries: %v", err)
	}

	entriesByID := make(map[int64]*model.Entry, len(entries))
	for _, entry := range entries {
		entriesByID[entry.ID] = entry
	}

	// Reorder the hydrated rows according to the deterministic ranking. The
	// query builder does not guarantee the rank order.
	result := make(model.Entries, 0, len(ranked))
	for _, rankedEntry := range ranked {
		if entry, ok := entriesByID[rankedEntry.ID]; ok {
			result = append(result, entry)
		}
	}

	return result, nil
}

// getRelatedSource loads the title/tags/publication view of the source entry.
// The user predicate makes a missing entry and another user's entry
// indistinguishable to the caller (both yield nil).
func (s *Storage) getRelatedSource(userID, entryID int64) (*related.Document, error) {
	var source related.Document
	var tags pq.StringArray

	err := s.db.QueryRow(`
		SELECT
			e.id,
			e.title,
			e.tags,
			e.published_at
		FROM entries e
		WHERE e.id = $1
		  AND e.user_id = $2
	`, entryID, userID).Scan(&source.ID, &source.Title, &tags, &source.PublishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: unable to get related source entry: %v", err)
	}

	source.Tags = []string(tags)
	return &source, nil
}

// fetchRelatedCandidates loads the bounded candidate pool. The SQL prefilter
// keeps only rows that share at least one normalized source term with the
// title or tags; the rough substring match is intentionally superset of the
// exact token scoring done in related.Rank. Candidates are capped with LIMIT
// and the cap selection itself is deterministic (newest first, ID desc).
func (s *Storage) fetchRelatedCandidates(userID, sourceID int64, source *related.Document) ([]related.Document, error) {
	terms := related.QueryTerms(*source)
	if len(terms) == 0 {
		return nil, nil
	}

	patterns := make([]string, 0, len(terms))
	for _, term := range terms {
		// Terms contain only letters, digits and Han ideographs, so no LIKE
		// wildcard escaping is required; values are bound as parameters.
		patterns = append(patterns, "%"+term.Text+"%")
	}

	query := `
		SELECT
			e.id,
			e.title,
			e.tags,
			e.published_at
		FROM entries e
		WHERE e.user_id = $1
		  AND e.id <> $2
		  AND e.status <> 'removed'
		  AND (
				lower(e.title) LIKE ANY($3::text[])
			 OR EXISTS (
					SELECT 1
					FROM unnest(e.tags) AS tag
					WHERE lower(tag) LIKE ANY($3::text[])
				)
		  )
		ORDER BY e.published_at DESC, e.id DESC
		LIMIT $4
	`

	rows, err := s.db.Query(query, userID, sourceID, pq.StringArray(patterns), related.CandidateLimit)
	if err != nil {
		return nil, fmt.Errorf("store: unable to fetch related candidates: %v", err)
	}
	defer rows.Close()

	candidates := make([]related.Document, 0, related.CandidateLimit)
	for rows.Next() {
		var candidate related.Document
		var tags pq.StringArray

		if err := rows.Scan(&candidate.ID, &candidate.Title, &tags, &candidate.PublishedAt); err != nil {
			return nil, fmt.Errorf("store: unable to fetch related candidate row: %v", err)
		}

		candidate.Tags = []string(tags)
		candidates = append(candidates, candidate)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: unable to iterate related candidate rows: %v", err)
	}

	return candidates, nil
}
