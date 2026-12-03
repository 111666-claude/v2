// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package manifest

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// ErrUserNotFound is returned when the manifest targets a username that
// does not exist in the database.
var ErrUserNotFound = errors.New("manifest: target user not found")

// Syncer applies a validated manifest to the storage layer.
type Syncer struct {
	store *storage.Storage
}

// NewSyncer creates a Syncer bound to the given storage.
func NewSyncer(store *storage.Storage) *Syncer {
	return &Syncer{store: store}
}

// Apply runs the whole synchronization in one database transaction. A
// validation or mid-flight database failure rolls back every change, so the
// database never ends up with half of the manifest applied. Rows that are
// absent from the manifest are always left in place: they simply stop being
// managed. Managed rows edited manually are reported as drift and never
// overwritten without the edit being reverted first.
func (s *Syncer) Apply(manifest *Manifest, secrets map[string]Credential) (*Report, error) {
	report := newReport()

	// Resolve all target users before opening the transaction so a missing
	// user fails the whole run with zero writes.
	userIDs := make(map[string]int64, len(manifest.Users))
	for _, user := range manifest.Users {
		storedUser, err := s.store.UserByUsername(user.Username)
		if err != nil {
			return nil, fmt.Errorf("manifest: unable to look up user %q: %w", user.Username, err)
		}
		if storedUser == nil {
			return nil, fmt.Errorf("%w: %q", ErrUserNotFound, user.Username)
		}
		userIDs[user.Username] = storedUser.ID
	}

	tx, err := s.store.BeginTx()
	if err != nil {
		return nil, err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			slog.Error("manifest: unable to rollback transaction", slog.Any("error", rollbackErr))
		}
	}()

	for i := range manifest.Users {
		user := &manifest.Users[i]
		if err := s.applyUser(tx, user.Username, userIDs[user.Username], user, secrets, report); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("manifest: unable to commit sync transaction: %w", err)
	}
	return report, nil
}

func (s *Syncer) applyUser(tx *sql.Tx, username string, userID int64, user *UserSubscriptions, secrets map[string]Credential, report *Report) error {
	categoryStates, err := s.store.ManagedCategoryStateByUser(userID)
	if err != nil {
		return err
	}
	feedStates, err := s.store.ManagedFeedStateByUser(userID)
	if err != nil {
		return err
	}

	// Reconcile categories first; feeds reference them. Keep the mapping of
	// reconciled category IDs to titles for feed fingerprinting.
	categoryIDByLowerTitle := make(map[string]int64, len(user.Categories))
	touchedCategoryIDs := make(map[int64]bool, len(user.Categories))
	for i := range user.Categories {
		desired := &user.Categories[i]
		category, err := s.reconcileCategory(tx, username, userID, desired, categoryStates, report)
		if err != nil {
			return err
		}
		categoryIDByLowerTitle[strings.ToLower(desired.Title)] = category.ID
		touchedCategoryIDs[category.ID] = true
	}

	desiredURLs := make(map[string]bool, len(user.Feeds))
	touchedFeedIDs := make(map[int64]bool, len(user.Feeds))
	urlEditedStates, err := s.findURLEditedStates(tx, userID, feedStates)
	if err != nil {
		return err
	}
	for i := range user.Feeds {
		desired := &user.Feeds[i]
		desiredURLs[desired.FeedURL] = true
		feedID, err := s.reconcileFeed(tx, username, userID, desired, categoryIDByLowerTitle, feedStates, urlEditedStates, secrets, report)
		if err != nil {
			return err
		}
		if feedID > 0 {
			touchedFeedIDs[feedID] = true
		}
	}

	if err := s.releaseOrphanCategories(tx, username, categoryStates, touchedCategoryIDs, report); err != nil {
		return err
	}
	return s.reportOrphanFeeds(tx, username, feedStates, desiredURLs, touchedFeedIDs, urlEditedStates, report)
}

func (s *Syncer) reconcileCategory(tx *sql.Tx, username string, userID int64, desired *Category, states map[int64]*storage.ManagedCategoryState, report *Report) (*model.Category, error) {
	desiredFingerprint := categoryFingerprint(desired)
	existing, err := storage.CategoryByTitleTx(tx, userID, desired.Title)
	if err != nil {
		return nil, err
	}

	if existing == nil {
		// A managed state row cannot exist without its category (the foreign
		// key cascades). If a state still references this title, a human
		// renamed the managed category: surface it instead of duplicating.
		if state := findCategoryStateByTitle(states, desired.Title); state != nil {
			renamed, err := storage.CategoryByIDTx(tx, userID, state.ID)
			if err != nil {
				return nil, err
			}
			if renamed != nil {
				report.addDrift(DriftManualCategoryEdit, username, desired.Title, "", renamed.Title, []string{"title"})
				return renamed, nil
			}
		}

		created, err := storage.CreateCategoryTx(tx, userID, &model.CategoryCreationRequest{
			Title:        desired.Title,
			HideGlobally: desired.HideGlobally,
		})
		if err != nil {
			return nil, err
		}
		if err := s.store.UpsertManagedCategoryState(tx, created.ID, userID, desired.Title, desiredFingerprint); err != nil {
			return nil, err
		}
		report.addChange(ChangeCategoryCreated, username, desired.Title, "", desired.Title)
		return created, nil
	}

	state, managed := states[existing.ID]
	if !managed {
		// The category pre-existed and is not yet managed: adopt it without
		// touching its content, then start tracking its desired state.
		if err := s.store.UpsertManagedCategoryState(tx, existing.ID, userID, desired.Title, desiredFingerprint); err != nil {
			return nil, err
		}
		report.addChange(ChangeCategoryAdopted, username, desired.Title, "", existing.Title)
		return existing, nil
	}

	liveFingerprint := liveCategoryFingerprint(existing)
	if liveFingerprint != state.DesiredFingerprint {
		// The live row no longer matches what the manifest last applied: a
		// human edited it. Preserve the edit whatever the new manifest says.
		report.addDrift(DriftManualCategoryEdit, username, desired.Title, "", existing.Title,
			categoryDriftFields(existing, desired))
		return existing, nil
	}

	if liveFingerprint == desiredFingerprint {
		report.addChange(ChangeCategorySkipped, username, desired.Title, "", existing.Title)
		return existing, nil
	}

	// No manual edit and the manifest changed: apply the new desired state.
	existing.Title = desired.Title
	existing.HideGlobally = desired.HideGlobally
	if err := storage.UpdateCategoryTx(tx, existing); err != nil {
		return nil, err
	}
	if err := s.store.UpsertManagedCategoryState(tx, existing.ID, userID, desired.Title, desiredFingerprint); err != nil {
		return nil, err
	}
	report.addChange(ChangeCategoryUpdated, username, desired.Title, "", existing.Title)
	return existing, nil
}

// reconcileFeed returns the ID of the matched feed, or 0 when the desired
// feed could not be matched to an existing row (the caller ignores the zero
// ID in the touched set).
func (s *Syncer) reconcileFeed(
	tx *sql.Tx,
	username string,
	userID int64,
	desired *Feed,
	categoryIDByLowerTitle map[string]int64,
	feedStates map[string]*storage.ManagedFeedState,
	urlEditedStates map[int64]*storage.ManagedFeedState,
	secrets map[string]Credential,
	report *Report,
) (int64, error) {
	desiredFingerprint := feedFingerprint(desired)
	targetCategoryID := categoryIDByLowerTitle[strings.ToLower(desired.Category)]
	wantUsername, wantPassword := resolveCredential(desired, secrets)

	existing, err := storage.FeedByURLTx(tx, userID, desired.FeedURL)
	if err != nil {
		return 0, err
	}

	if existing == nil {
		// If a managed feed's URL was edited manually, its state will be in
		// urlEditedStates. Report drift and keep the edited row instead of
		// creating a duplicate at the original URL.
		for _, state := range urlEditedStates {
			if state.NormalizedFeedURL == desired.FeedURL {
				edited, err := storage.FeedByIDTx(tx, userID, state.ID)
				if err != nil {
					return 0, err
				}
				if edited != nil {
					report.addDrift(DriftManualFeedEdit, username, desired.Category, desired.FeedURL, edited.Title, []string{"feed_url"})
					return edited.ID, nil
				}
			}
		}
		return s.createManagedFeed(tx, username, userID, desired, targetCategoryID, desiredFingerprint, secrets, report)
	}

	state, managed := feedStates[desired.FeedURL]
	if !managed {
		// A feed with the same normalized URL already exists but was created
		// outside the manifest. Adopt it as-is (no overwrite) and begin
		// tracking its desired state.
		if err := s.store.UpsertManagedFeedState(tx, existing.ID, userID, desired.FeedURL, desiredFingerprint); err != nil {
			return 0, err
		}
		report.addChange(ChangeFeedAdopted, username, desired.Category, desired.FeedURL, existing.Title)
		return existing.ID, nil
	}

	categoryTitle, err := categoryTitleForFeed(tx, userID, existing)
	if err != nil {
		return 0, err
	}
	liveFingerprint := liveFeedFingerprint(existing, categoryTitle)
	credentialDrifted := existing.Username != wantUsername || existing.Password != wantPassword

	if liveFingerprint != state.DesiredFingerprint {
		// A non-credential managed attribute was edited manually. Whatever
		// the new manifest says, keep the row and report the drift.
		report.addDrift(DriftManualFeedEdit, username, desired.Category, desired.FeedURL, existing.Title,
			feedDriftFields(existing, desired, targetCategoryID, categoryTitle, wantUsername, wantPassword))
		return existing.ID, nil
	}

	if liveFingerprint == desiredFingerprint {
		if !credentialDrifted {
			report.addChange(ChangeFeedSkipped, username, desired.Category, desired.FeedURL, existing.Title)
			return existing.ID, nil
		}
		// Only the credentials from the protected secrets file changed;
		// applying the desired state rotates them without touching anything
		// a user could have edited in the UI.
	} else {
		// The manifest changed since the last apply and no managed attribute
		// was edited manually, so the new desired state is safe to apply.
	}

	// No manual edit of managed attributes: either the manifest changed or
	// credentials were rotated in the secrets file. Applying the desired
	// state cannot clobber a human change.
	applyDesiredFeed(existing, desired, targetCategoryID, secrets)
	if err := storage.UpdateManagedFeedTx(tx, existing); err != nil {
		return 0, err
	}
	if err := s.store.UpsertManagedFeedState(tx, existing.ID, userID, desired.FeedURL, desiredFingerprint); err != nil {
		return 0, err
	}
	report.addChange(ChangeFeedUpdated, username, desired.Category, desired.FeedURL, existing.Title)
	return existing.ID, nil
}

func (s *Syncer) createManagedFeed(tx *sql.Tx, username string, userID int64, desired *Feed, categoryID int64, fingerprint string, secrets map[string]Credential, report *Report) (int64, error) {
	feed := &model.Feed{
		UserID:      userID,
		Title:       desired.Title,
		FeedURL:     desired.FeedURL,
		SiteURL:     desired.SiteURL,
		Description: "",
		Category:    &model.Category{ID: categoryID},
	}
	applyDesiredFeed(feed, desired, categoryID, secrets)

	if err := storage.CreateFeedTx(tx, feed); err != nil {
		return 0, err
	}
	if err := s.store.UpsertManagedFeedState(tx, feed.ID, userID, desired.FeedURL, fingerprint); err != nil {
		return 0, err
	}
	report.addChange(ChangeFeedCreated, username, desired.Category, desired.FeedURL, desired.Title)
	return feed.ID, nil
}

// releaseOrphanCategories stops tracking managed categories that no longer
// appear in the manifest. The underlying categories are intentionally kept.
func (s *Syncer) releaseOrphanCategories(tx *sql.Tx, username string, states map[int64]*storage.ManagedCategoryState, touched map[int64]bool, report *Report) error {
	for id, state := range states {
		if touched[id] {
			continue
		}
		if err := s.store.DeleteManagedCategoryState(tx, id); err != nil {
			return err
		}
		report.addChange(ChangeCategoryReleased, username, state.ManifestTitle, "", state.ManifestTitle)
	}
	return nil
}

// reportOrphanFeeds handles managed feed states that no longer correspond to
// a desired URL. When the underlying row is still present, its URL was
// edited manually and the drift is reported; otherwise the feed was removed
// from the manifest (or deleted through the application), so tracking stops.
func (s *Syncer) reportOrphanFeeds(tx *sql.Tx, username string, states map[string]*storage.ManagedFeedState, desiredURLs map[string]bool, touchedFeedIDs map[int64]bool, urlEditedStates map[int64]*storage.ManagedFeedState, report *Report) error {
	for normalizedURL, state := range states {
		if _, wanted := desiredURLs[normalizedURL]; wanted {
			continue
		}

		if urlEditedStates[state.ID] != nil {
			if touchedFeedIDs[state.ID] {
				// Already reported as a manual URL edit during reconciliation.
				continue
			}
			feed, err := storage.FeedByIDTx(tx, state.UserID, state.ID)
			if err != nil {
				return err
			}
			title := state.NormalizedFeedURL
			if feed != nil {
				title = feed.Title
			}
			report.addDrift(DriftManualFeedEdit, username, "", normalizedURL, title, []string{"feed_url"})
			continue
		}

		// The feed left the manifest while the row still exists: release
		// management without deleting anything. A missing row means the feed
		// was deleted through the application; the state just goes away too.
		if err := s.store.DeleteManagedFeedState(tx, state.ID); err != nil {
			return err
		}
		feed, err := storage.FeedByIDTx(tx, state.UserID, state.ID)
		if err != nil {
			return err
		}
		title := state.NormalizedFeedURL
		if feed != nil {
			title = feed.Title
		}
		report.addChange(ChangeFeedReleased, username, "", normalizedURL, title)
	}
	return nil
}

func findCategoryStateByTitle(states map[int64]*storage.ManagedCategoryState, title string) *storage.ManagedCategoryState {
	for _, state := range states {
		if strings.EqualFold(state.ManifestTitle, title) {
			return state
		}
	}
	return nil
}

// findURLEditedStates returns managed feed states whose live feed row no
// longer has the stored normalized URL, i.e. the URL was edited manually.
func (s *Syncer) findURLEditedStates(tx *sql.Tx, userID int64, states map[string]*storage.ManagedFeedState) (map[int64]*storage.ManagedFeedState, error) {
	edited := make(map[int64]*storage.ManagedFeedState)
	for _, state := range states {
		feed, err := storage.FeedByIDTx(tx, userID, state.ID)
		if err != nil {
			return nil, err
		}
		if feed != nil && feed.FeedURL != state.NormalizedFeedURL {
			edited[state.ID] = state
		}
	}
	return edited, nil
}

func categoryTitleForFeed(tx *sql.Tx, userID int64, feed *model.Feed) (string, error) {
	if feed.Category == nil || feed.Category.ID == 0 {
		return "", nil
	}
	category, err := storage.CategoryByIDTx(tx, userID, feed.Category.ID)
	if err != nil {
		return "", err
	}
	if category == nil {
		return "", nil
	}
	return category.Title, nil
}

func resolveCredential(desired *Feed, secrets map[string]Credential) (username, password string) {
	if desired.CredentialRef == "" {
		return "", ""
	}
	credential := secrets[desired.CredentialRef]
	return credential.Username, credential.Password
}

// applyDesiredFeed copies manifest-managed attributes onto a feed row.
// Credentials come exclusively from the protected secrets file; the feed URL
// itself never carries userinfo (rejected at validation), so no secret can
// enter through the manifest document.
func applyDesiredFeed(feed *model.Feed, desired *Feed, categoryID int64, secrets map[string]Credential) {
	feed.FeedURL = desired.FeedURL
	feed.SiteURL = desired.SiteURL
	feed.Title = desired.Title
	feed.Category = &model.Category{ID: categoryID}
	feed.Disabled = desired.Disabled
	feed.Crawler = desired.Crawler
	feed.IgnoreHTTPCache = desired.IgnoreHTTPCache
	feed.AllowSelfSignedCertificates = desired.AllowSelfSignedCertificates
	feed.FetchViaProxy = desired.FetchViaProxy
	feed.HideGlobally = desired.HideGlobally
	feed.DisableHTTP2 = desired.DisableHTTP2
	feed.NoMediaPlayer = desired.NoMediaPlayer
	feed.IgnoreEntryUpdates = desired.IgnoreEntryUpdates
	feed.UserAgent = desired.UserAgent
	feed.Cookie = desired.Cookie
	feed.ScraperRules = desired.ScraperRules
	feed.RewriteRules = desired.RewriteRules
	feed.BlocklistRules = desired.BlocklistRules
	feed.KeeplistRules = desired.KeeplistRules
	feed.BlockFilterEntryRules = desired.BlockFilterEntryRules
	feed.KeepFilterEntryRules = desired.KeepFilterEntryRules
	feed.UrlRewriteRules = desired.URLRewriteRules
	feed.ProxyURL = desired.ProxyURL

	feed.Username, feed.Password = resolveCredential(desired, secrets)
}

func categoryDriftFields(existing *model.Category, desired *Category) []string {
	var fields []string
	if existing.Title != desired.Title {
		fields = append(fields, "title")
	}
	if existing.HideGlobally != desired.HideGlobally {
		fields = append(fields, "hide_globally")
	}
	return fields
}

// feedDriftFields returns the manifest-managed attributes whose live value
// differs from the desired value. Field names are attribute keys, never
// values, so no secret is reported.
func feedDriftFields(existing *model.Feed, desired *Feed, targetCategoryID int64, liveCategoryTitle, wantUsername, wantPassword string) []string {
	var fields []string
	add := func(name string, differs bool) {
		if differs {
			fields = append(fields, name)
		}
	}

	add("title", existing.Title != desired.Title)
	add("site_url", existing.SiteURL != desired.SiteURL)
	add("category_id", existing.Category == nil || existing.Category.ID != targetCategoryID)
	if !strings.EqualFold(liveCategoryTitle, desired.Category) {
		fields = append(fields, "category_title")
	}
	add("disabled", existing.Disabled != desired.Disabled)
	add("crawler", existing.Crawler != desired.Crawler)
	add("ignore_http_cache", existing.IgnoreHTTPCache != desired.IgnoreHTTPCache)
	add("allow_self_signed_certificates", existing.AllowSelfSignedCertificates != desired.AllowSelfSignedCertificates)
	add("fetch_via_proxy", existing.FetchViaProxy != desired.FetchViaProxy)
	add("hide_globally", existing.HideGlobally != desired.HideGlobally)
	add("disable_http2", existing.DisableHTTP2 != desired.DisableHTTP2)
	add("no_media_player", existing.NoMediaPlayer != desired.NoMediaPlayer)
	add("ignore_entry_updates", existing.IgnoreEntryUpdates != desired.IgnoreEntryUpdates)
	add("user_agent", existing.UserAgent != desired.UserAgent)
	add("cookie", existing.Cookie != desired.Cookie)
	add("scraper_rules", existing.ScraperRules != desired.ScraperRules)
	add("rewrite_rules", existing.RewriteRules != desired.RewriteRules)
	add("blocklist_rules", existing.BlocklistRules != desired.BlocklistRules)
	add("keeplist_rules", existing.KeeplistRules != desired.KeeplistRules)
	add("block_filter_entry_rules", existing.BlockFilterEntryRules != desired.BlockFilterEntryRules)
	add("keep_filter_entry_rules", existing.KeepFilterEntryRules != desired.KeepFilterEntryRules)
	add("urlrewrite_rules", existing.UrlRewriteRules != desired.URLRewriteRules)
	add("proxy_url", existing.ProxyURL != desired.ProxyURL)
	// Only field names are reported; the credential values never leave the
	// database layer.
	add("username", existing.Username != wantUsername)
	add("password", existing.Password != wantPassword)
	return fields
}
