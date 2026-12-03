// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage // import "miniflux.app/v2/internal/storage"

import (
	"database/sql"
	"errors"
	"fmt"

	"miniflux.app/v2/internal/model"
)

// transactional helpers used by the manifest sync engine. Everything the
// engine touches goes through these helpers so a single *sql.Tx covers the
// whole apply phase: any error rolls back every row of the batch.

// CategoryByTitleTx finds a category by case-insensitive title within a
// transaction. It returns (nil, nil) when no category matches.
func CategoryByTitleTx(tx *sql.Tx, userID int64, title string) (*model.Category, error) {
	var category model.Category
	query := `SELECT id, user_id, title, hide_globally FROM categories WHERE user_id = $1 AND lower(title)=lower($2) ORDER BY title=$3 DESC, id ASC LIMIT 1`
	err := tx.QueryRow(query, userID, title, title).Scan(&category.ID, &category.UserID, &category.Title, &category.HideGlobally)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("store: unable to fetch category by title: %w", err)
	default:
		return &category, nil
	}
}

// CategoryByIDTx fetches a category by ID within a transaction. It returns
// (nil, nil) when the category does not exist.
func CategoryByIDTx(tx *sql.Tx, userID, categoryID int64) (*model.Category, error) {
	var category model.Category
	query := `SELECT id, user_id, title, hide_globally FROM categories WHERE user_id = $1 AND id = $2`
	err := tx.QueryRow(query, userID, categoryID).Scan(&category.ID, &category.UserID, &category.Title, &category.HideGlobally)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("store: unable to fetch category: %w", err)
	default:
		return &category, nil
	}
}

// CreateCategoryTx creates a category within a transaction.
func CreateCategoryTx(tx *sql.Tx, userID int64, request *model.CategoryCreationRequest) (*model.Category, error) {
	var category model.Category
	query := `
		INSERT INTO categories
			(user_id, title, hide_globally)
		VALUES
			($1, $2, $3)
		RETURNING
			id, user_id, title, hide_globally
	`
	err := tx.QueryRow(query, userID, request.Title, request.HideGlobally).Scan(
		&category.ID, &category.UserID, &category.Title, &category.HideGlobally,
	)
	if err != nil {
		return nil, fmt.Errorf("store: unable to create category %q: %w", request.Title, err)
	}
	return &category, nil
}

// UpdateCategoryTx updates a category within a transaction.
func UpdateCategoryTx(tx *sql.Tx, category *model.Category) error {
	query := `UPDATE categories SET title=$1, hide_globally=$2 WHERE id=$3 AND user_id=$4`
	if _, err := tx.Exec(query, category.Title, category.HideGlobally, category.ID, category.UserID); err != nil {
		return fmt.Errorf("store: unable to update category #%d: %w", category.ID, err)
	}
	return nil
}

// FeedByURLTx finds a feed by its stored URL within a transaction. It
// returns (nil, nil) when the feed does not exist.
func FeedByURLTx(tx *sql.Tx, userID int64, feedURL string) (*model.Feed, error) {
	return scanFeed(tx.QueryRow(`
		SELECT
			id, user_id, feed_url, site_url, title, description, language,
			checked_at, next_check_at, etag_header, last_modified_header,
			parsing_error_msg, parsing_error_count,
			scraper_rules, rewrite_rules, blocklist_rules, keeplist_rules,
			block_filter_entry_rules, keep_filter_entry_rules, url_rewrite_rules,
			user_agent, cookie, username, password, disabled, no_media_player,
			ignore_http_cache, allow_self_signed_certificates, fetch_via_proxy,
			hide_globally, disable_http2, crawler, ignore_entry_updates,
			apprise_service_urls, webhook_url, ntfy_enabled, ntfy_priority,
			ntfy_topic, pushover_enabled, pushover_priority, proxy_url,
			category_id
		FROM feeds
		WHERE user_id = $1 AND feed_url = $2
		LIMIT 1
	`, userID, feedURL))
}

// FeedByIDTx fetches a feed by ID within a transaction. It returns
// (nil, nil) when the feed does not exist.
func FeedByIDTx(tx *sql.Tx, userID, feedID int64) (*model.Feed, error) {
	return scanFeed(tx.QueryRow(`
		SELECT
			id, user_id, feed_url, site_url, title, description, language,
			checked_at, next_check_at, etag_header, last_modified_header,
			parsing_error_msg, parsing_error_count,
			scraper_rules, rewrite_rules, blocklist_rules, keeplist_rules,
			block_filter_entry_rules, keep_filter_entry_rules, url_rewrite_rules,
			user_agent, cookie, username, password, disabled, no_media_player,
			ignore_http_cache, allow_self_signed_certificates, fetch_via_proxy,
			hide_globally, disable_http2, crawler, ignore_entry_updates,
			apprise_service_urls, webhook_url, ntfy_enabled, ntfy_priority,
			ntfy_topic, pushover_enabled, pushover_priority, proxy_url,
			category_id
		FROM feeds
		WHERE user_id = $1 AND id = $2
		LIMIT 1
	`, userID, feedID))
}

func scanFeed(row *sql.Row) (*model.Feed, error) {
	var feed model.Feed
	feed.Category = new(model.Category)
	err := row.Scan(
		&feed.ID, &feed.UserID, &feed.FeedURL, &feed.SiteURL, &feed.Title, &feed.Description, &feed.Language,
		&feed.CheckedAt, &feed.NextCheckAt, &feed.EtagHeader, &feed.LastModifiedHeader,
		&feed.ParsingErrorMsg, &feed.ParsingErrorCount,
		&feed.ScraperRules, &feed.RewriteRules, &feed.BlocklistRules, &feed.KeeplistRules,
		&feed.BlockFilterEntryRules, &feed.KeepFilterEntryRules, &feed.UrlRewriteRules,
		&feed.UserAgent, &feed.Cookie, &feed.Username, &feed.Password, &feed.Disabled, &feed.NoMediaPlayer,
		&feed.IgnoreHTTPCache, &feed.AllowSelfSignedCertificates, &feed.FetchViaProxy,
		&feed.HideGlobally, &feed.DisableHTTP2, &feed.Crawler, &feed.IgnoreEntryUpdates,
		&feed.AppriseServiceURLs, &feed.WebhookURL, &feed.NtfyEnabled, &feed.NtfyPriority,
		&feed.NtfyTopic, &feed.PushoverEnabled, &feed.PushoverPriority, &feed.ProxyURL,
		&feed.Category.ID,
	)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("store: unable to scan feed: %w", err)
	default:
		return &feed, nil
	}
}

// CreateFeedTx inserts a feed row within a transaction. It deliberately
// performs no network fetch: the scheduler picks up new feeds on its next
// pass, keeping the transaction short and fully rollback-able.
func CreateFeedTx(tx *sql.Tx, feed *model.Feed) error {
	query := `
		INSERT INTO feeds (
			feed_url, site_url, title, description, category_id, user_id,
			crawler, user_agent, cookie, username, password, disabled,
			scraper_rules, rewrite_rules, blocklist_rules, keeplist_rules,
			block_filter_entry_rules, keep_filter_entry_rules,
			ignore_http_cache, allow_self_signed_certificates, fetch_via_proxy,
			hide_globally, url_rewrite_rules, no_media_player, disable_http2,
			proxy_url, ignore_entry_updates, next_check_at, checked_at
		)
		VALUES
			($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, now(), now())
		RETURNING id
	`
	err := tx.QueryRow(query,
		feed.FeedURL, feed.SiteURL, feed.Title, feed.Description, feed.Category.ID, feed.UserID,
		feed.Crawler, feed.UserAgent, feed.Cookie, feed.Username, feed.Password, feed.Disabled,
		feed.ScraperRules, feed.RewriteRules, feed.BlocklistRules, feed.KeeplistRules,
		feed.BlockFilterEntryRules, feed.KeepFilterEntryRules,
		feed.IgnoreHTTPCache, feed.AllowSelfSignedCertificates, feed.FetchViaProxy,
		feed.HideGlobally, feed.UrlRewriteRules, feed.NoMediaPlayer, feed.DisableHTTP2,
		feed.ProxyURL, feed.IgnoreEntryUpdates,
	).Scan(&feed.ID)
	if err != nil {
		return fmt.Errorf("store: unable to create feed %q: %w", feed.FeedURL, err)
	}
	return nil
}

// UpdateManagedFeedTx updates only the manifest-managed columns of a feed
// within a transaction, preserving runtime columns such as ETag, parsing
// error counters and check scheduling.
func UpdateManagedFeedTx(tx *sql.Tx, feed *model.Feed) error {
	query := `
		UPDATE feeds SET
			feed_url = $1,
			site_url = $2,
			title = $3,
			category_id = $4,
			crawler = $5,
			user_agent = $6,
			cookie = $7,
			username = $8,
			password = $9,
			disabled = $10,
			scraper_rules = $11,
			rewrite_rules = $12,
			blocklist_rules = $13,
			keeplist_rules = $14,
			block_filter_entry_rules = $15,
			keep_filter_entry_rules = $16,
			ignore_http_cache = $17,
			allow_self_signed_certificates = $18,
			fetch_via_proxy = $19,
			hide_globally = $20,
			url_rewrite_rules = $21,
			no_media_player = $22,
			disable_http2 = $23,
			proxy_url = $24,
			ignore_entry_updates = $25
		WHERE id = $26 AND user_id = $27
	`
	_, err := tx.Exec(query,
		feed.FeedURL, feed.SiteURL, feed.Title, feed.Category.ID,
		feed.Crawler, feed.UserAgent, feed.Cookie, feed.Username, feed.Password, feed.Disabled,
		feed.ScraperRules, feed.RewriteRules, feed.BlocklistRules, feed.KeeplistRules,
		feed.BlockFilterEntryRules, feed.KeepFilterEntryRules,
		feed.IgnoreHTTPCache, feed.AllowSelfSignedCertificates, feed.FetchViaProxy,
		feed.HideGlobally, feed.UrlRewriteRules, feed.NoMediaPlayer, feed.DisableHTTP2,
		feed.ProxyURL, feed.IgnoreEntryUpdates,
		feed.ID, feed.UserID,
	)
	if err != nil {
		return fmt.Errorf("store: unable to update managed feed #%d: %w", feed.ID, err)
	}
	return nil
}
