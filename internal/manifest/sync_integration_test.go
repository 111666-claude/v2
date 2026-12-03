// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package manifest

import (
	"testing"

	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage/testexport"
)

func twoUserManifest() *Manifest {
	return &Manifest{
		Version: SupportedManifestVersion,
		Users: []UserSubscriptions{
			{
				Username: "alice",
				Categories: []Category{
					{Title: "Tech"},
					{Title: "News"},
				},
				Feeds: []Feed{
					{Title: "Example Blog", FeedURL: "https://blog.example.com/rss", Category: "Tech", Disabled: true},
					{Title: "World News", FeedURL: "https://news.example.org/rss", Category: "News"},
				},
			},
			{
				Username: "bob",
				Categories: []Category{
					{Title: "Hobbies"},
				},
				Feeds: []Feed{
					{Title: "Trail Running", FeedURL: "https://trails.example.net/feed", Category: "Hobbies"},
				},
			},
		},
	}
}

func TestManifestSyncCreatesCategoriesAndFeedsForTwoUsers(t *testing.T) {
	store := openSyncTestDatabase(t)
	alice := createSyncTestUser(t, store, "alice")
	bob := createSyncTestUser(t, store, "bob")

	report, err := NewSyncer(store).Apply(twoUserManifest(), nil)
	if err != nil {
		t.Fatalf("first apply failed: %v", err)
	}

	// Each new Miniflux user gets a default "All" category, so the two
	// users hold 3 manifest categories plus their 2 defaults.
	if got := countRows(t, store, `SELECT count(*) FROM categories WHERE user_id IN ($1, $2)`, alice.ID, bob.ID); got != 5 {
		t.Fatalf("expected 5 categories (3 manifest + 2 defaults), got %d", got)
	}
	if got := countRows(t, store, `SELECT count(*) FROM feeds WHERE user_id IN ($1, $2)`, alice.ID, bob.ID); got != 3 {
		t.Fatalf("expected 3 feeds, got %d", got)
	}
	if got := countRows(t, store, `SELECT count(*) FROM managed_categories WHERE user_id IN ($1, $2)`, alice.ID, bob.ID); got != 3 {
		t.Fatalf("expected 3 managed category states, got %d", got)
	}
	if got := countRows(t, store, `SELECT count(*) FROM managed_feeds WHERE user_id IN ($1, $2)`, alice.ID, bob.ID); got != 3 {
		t.Fatalf("expected 3 managed feed states, got %d", got)
	}

	created := 0
	for _, change := range report.Changes {
		if change.Kind == ChangeCategoryCreated || change.Kind == ChangeFeedCreated {
			created++
		}
	}
	if created != 6 {
		t.Fatalf("expected 6 create changes, got %d: %+v", created, report.Changes)
	}
	if len(report.Drifts) != 0 {
		t.Fatalf("expected no drift on first apply, got %+v", report.Drifts)
	}

	var disabled bool
	if err := testexport.DB(store).QueryRow(`SELECT disabled FROM feeds WHERE feed_url = 'https://blog.example.com/rss'`).Scan(&disabled); err != nil {
		t.Fatal(err)
	}
	if !disabled {
		t.Fatal("the managed feed should be disabled as declared in the manifest")
	}
}

func TestManifestSyncIsIdempotentOnRepeatedRuns(t *testing.T) {
	store := openSyncTestDatabase(t)
	alice := createSyncTestUser(t, store, "alice")
	bob := createSyncTestUser(t, store, "bob")

	syncer := NewSyncer(store)
	first, err := syncer.Apply(twoUserManifest(), nil)
	if err != nil {
		t.Fatalf("first apply failed: %v", err)
	}
	second, err := syncer.Apply(twoUserManifest(), nil)
	if err != nil {
		t.Fatalf("second apply failed: %v", err)
	}

	if got := countRows(t, store, `SELECT count(*) FROM feeds WHERE user_id IN ($1, $2)`, alice.ID, bob.ID); got != 3 {
		t.Fatalf("expected still 3 feeds after re-sync, got %d", got)
	}
	if got := countRows(t, store, `SELECT count(*) FROM categories WHERE user_id IN ($1, $2)`, alice.ID, bob.ID); got != 5 {
		t.Fatalf("expected still 5 categories (3 manifest + 2 defaults) after re-sync, got %d", got)
	}

	for _, change := range second.Changes {
		if change.Kind != ChangeCategorySkipped && change.Kind != ChangeFeedSkipped {
			t.Fatalf("repeated sync must only report skips, got %+v", second.Changes)
		}
	}
	if len(second.Drifts) != 0 {
		t.Fatalf("repeated sync must report no drift, got %+v", second.Drifts)
	}
	if len(first.Changes) != len(second.Changes) {
		t.Fatalf("both runs must reconcile the same number of rows: %d != %d", len(first.Changes), len(second.Changes))
	}
}

func TestManifestSyncAppliesManifestChangesButPreservesManualEdits(t *testing.T) {
	store := openSyncTestDatabase(t)
	alice := createSyncTestUser(t, store, "alice")

	original := &Manifest{
		Version: SupportedManifestVersion,
		Users: []UserSubscriptions{{
			Username:   "alice",
			Categories: []Category{{Title: "Tech"}},
			Feeds: []Feed{
				{Title: "Example Blog", FeedURL: "https://blog.example.com/rss", Category: "Tech"},
			},
		}},
	}
	if _, err := NewSyncer(store).Apply(original, nil); err != nil {
		t.Fatalf("initial apply failed: %v", err)
	}

	// A manual rename of the feed through the regular application path.
	if _, err := testexport.DB(store).Exec(`UPDATE feeds SET title = 'Renamed By Human' WHERE user_id = $1 AND feed_url = $2`,
		alice.ID, "https://blog.example.com/rss"); err != nil {
		t.Fatal(err)
	}

	updated := &Manifest{
		Version: SupportedManifestVersion,
		Users: []UserSubscriptions{{
			Username:   "alice",
			Categories: []Category{{Title: "Tech"}},
			Feeds: []Feed{
				{Title: "New Manifest Title", FeedURL: "https://blog.example.com/rss", Category: "Tech"},
			},
		}},
	}
	report, err := NewSyncer(store).Apply(updated, nil)
	if err != nil {
		t.Fatalf("updated apply failed: %v", err)
	}

	if len(report.Drifts) != 1 || report.Drifts[0].Kind != DriftManualFeedEdit {
		t.Fatalf("expected one manual feed drift, got %+v", report.Drifts)
	}

	var liveTitle string
	if err := testexport.DB(store).QueryRow(`SELECT title FROM feeds WHERE user_id = $1 AND feed_url = $2`,
		alice.ID, "https://blog.example.com/rss").Scan(&liveTitle); err != nil {
		t.Fatal(err)
	}
	if liveTitle != "Renamed By Human" {
		t.Fatalf("manual title must be preserved, got %q", liveTitle)
	}

	// Reverting the manual edit lets the next sync apply the manifest value.
	if _, err := testexport.DB(store).Exec(`UPDATE feeds SET title = 'Example Blog' WHERE user_id = $1 AND feed_url = $2`,
		alice.ID, "https://blog.example.com/rss"); err != nil {
		t.Fatal(err)
	}
	report, err = NewSyncer(store).Apply(updated, nil)
	if err != nil {
		t.Fatalf("third apply failed: %v", err)
	}
	if len(report.Drifts) != 0 {
		t.Fatalf("expected no drift after reverting the manual edit, got %+v", report.Drifts)
	}
	if err := testexport.DB(store).QueryRow(`SELECT title FROM feeds WHERE user_id = $1 AND feed_url = $2`,
		alice.ID, "https://blog.example.com/rss").Scan(&liveTitle); err != nil {
		t.Fatal(err)
	}
	if liveTitle != "New Manifest Title" {
		t.Fatalf("manifest title should now be applied, got %q", liveTitle)
	}
}

func TestManifestSyncKeepsAbsentRowsAndReleasesRemovedOnes(t *testing.T) {
	store := openSyncTestDatabase(t)
	alice := createSyncTestUser(t, store, "alice")

	original := &Manifest{
		Version: SupportedManifestVersion,
		Users: []UserSubscriptions{{
			Username: "alice",
			Categories: []Category{
				{Title: "Tech"},
				{Title: "Extra"},
			},
			Feeds: []Feed{
				{Title: "Managed", FeedURL: "https://managed.example.com/rss", Category: "Tech"},
				{Title: "Dropped Soon", FeedURL: "https://dropped.example.com/rss", Category: "Extra"},
			},
		}},
	}
	if _, err := NewSyncer(store).Apply(original, nil); err != nil {
		t.Fatalf("initial apply failed: %v", err)
	}

	// A feed and category created manually, absent from every manifest.
	manualCategory, err := store.CreateCategory(alice.ID, &model.CategoryCreationRequest{Title: "Manual Category"})
	if err != nil {
		t.Fatal(err)
	}
	manualFeed := &model.Feed{
		UserID:   alice.ID,
		Title:    "Manual Feed",
		FeedURL:  "https://manual.example.com/rss",
		SiteURL:  "https://manual.example.com/",
		Category: manualCategory,
	}
	if err := store.CreateFeed(manualFeed); err != nil {
		t.Fatal(err)
	}

	updated := &Manifest{
		Version: SupportedManifestVersion,
		Users: []UserSubscriptions{{
			Username:   "alice",
			Categories: []Category{{Title: "Tech"}},
			Feeds: []Feed{
				{Title: "Managed", FeedURL: "https://managed.example.com/rss", Category: "Tech"},
			},
		}},
	}
	report, err := NewSyncer(store).Apply(updated, nil)
	if err != nil {
		t.Fatalf("updated apply failed: %v", err)
	}

	if got := countRows(t, store, `SELECT count(*) FROM feeds WHERE user_id = $1`, alice.ID); got != 3 {
		t.Fatalf("all three feed rows must be kept, got %d", got)
	}
	if got := countRows(t, store, `SELECT count(*) FROM categories WHERE user_id = $1`, alice.ID); got != 4 {
		t.Fatalf("all four category rows (All default, Tech, Extra, manual) must be kept, got %d", got)
	}
	if got := countRows(t, store, `SELECT count(*) FROM managed_feeds WHERE user_id = $1`, alice.ID); got != 1 {
		t.Fatalf("only one feed should remain managed, got %d", got)
	}
	if got := countRows(t, store, `SELECT count(*) FROM managed_categories WHERE user_id = $1`, alice.ID); got != 1 {
		t.Fatalf("only one category should remain managed, got %d", got)
	}

	released := 0
	for _, change := range report.Changes {
		if change.Kind == ChangeFeedReleased || change.Kind == ChangeCategoryReleased {
			released++
		}
	}
	if released != 2 {
		t.Fatalf("expected 2 release changes, got %+v", report.Changes)
	}
}

func TestManifestSyncRollsBackOnInjectedDatabaseFailure(t *testing.T) {
	store := openSyncTestDatabase(t)
	alice := createSyncTestUser(t, store, "alice")

	original := &Manifest{
		Version: SupportedManifestVersion,
		Users: []UserSubscriptions{{
			Username:   "alice",
			Categories: []Category{{Title: "Tech"}},
			Feeds: []Feed{
				{Title: "Stable", FeedURL: "https://stable.example.com/rss", Category: "Tech"},
			},
		}},
	}
	if _, err := NewSyncer(store).Apply(original, nil); err != nil {
		t.Fatalf("initial apply failed: %v", err)
	}

	teardown := injectFeedWriteFailure(t, store, alice.ID)
	defer teardown()

	failing := &Manifest{
		Version: SupportedManifestVersion,
		Users: []UserSubscriptions{{
			Username:   "alice",
			Categories: []Category{{Title: "Tech"}, {Title: "More"}},
			Feeds: []Feed{
				{Title: "Stable", FeedURL: "https://stable.example.com/rss", Category: "Tech"},
				{Title: "New One", FeedURL: "https://new1.example.com/rss", Category: "More"},
				{Title: "New Two", FeedURL: "https://new2.example.com/rss", Category: "More"},
			},
		}},
	}
	if _, err := NewSyncer(store).Apply(failing, nil); err == nil {
		t.Fatal("expected the injected failure to abort the sync")
	}

	if got := countRows(t, store, `SELECT count(*) FROM feeds WHERE user_id = $1`, alice.ID); got != 1 {
		t.Fatalf("expected only the original feed after rollback, got %d", got)
	}
	if got := countRows(t, store, `SELECT count(*) FROM categories WHERE user_id = $1`, alice.ID); got != 2 {
		t.Fatalf("expected the original manifest category plus the All default after rollback, got %d", got)
	}
	if got := countRows(t, store, `SELECT count(*) FROM managed_feeds WHERE user_id = $1`, alice.ID); got != 1 {
		t.Fatalf("expected only the original managed state after rollback, got %d", got)
	}
}

func TestManifestSyncFailsForUnknownUserWithoutWrites(t *testing.T) {
	store := openSyncTestDatabase(t)
	alice := createSyncTestUser(t, store, "alice")

	beforeFeeds := countRows(t, store, `SELECT count(*) FROM feeds WHERE user_id = $1`, alice.ID)
	beforeCategories := countRows(t, store, `SELECT count(*) FROM categories WHERE user_id = $1`, alice.ID)

	if _, err := NewSyncer(store).Apply(twoUserManifest(), nil); err == nil {
		t.Fatal("expected an error because user bob does not exist")
	}

	if got := countRows(t, store, `SELECT count(*) FROM feeds WHERE user_id = $1`, alice.ID); got != beforeFeeds {
		t.Fatal("feed count changed despite the unknown-user failure")
	}
	if got := countRows(t, store, `SELECT count(*) FROM categories WHERE user_id = $1`, alice.ID); got != beforeCategories {
		t.Fatal("category count changed despite the unknown-user failure")
	}
}

func TestManifestSyncDetectsManualCategoryRenameAndManualFeedURLEdit(t *testing.T) {
	store := openSyncTestDatabase(t)
	alice := createSyncTestUser(t, store, "alice")

	original := &Manifest{
		Version: SupportedManifestVersion,
		Users: []UserSubscriptions{{
			Username:   "alice",
			Categories: []Category{{Title: "Tech"}},
			Feeds: []Feed{
				{Title: "Example Blog", FeedURL: "https://blog.example.com/rss", Category: "Tech"},
			},
		}},
	}
	if _, err := NewSyncer(store).Apply(original, nil); err != nil {
		t.Fatalf("initial apply failed: %v", err)
	}

	// Rename the managed category and change the feed URL manually. The
	// WHERE clause targets the managed category only: each user also owns
	// the default "All" category, which must stay untouched.
	if _, err := testexport.DB(store).Exec(`UPDATE categories SET title = 'Renamed Category' WHERE user_id = $1 AND title = 'Tech'`, alice.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := testexport.DB(store).Exec(`UPDATE feeds SET feed_url = 'https://edited.example.com/rss' WHERE user_id = $1`, alice.ID); err != nil {
		t.Fatal(err)
	}

	report, err := NewSyncer(store).Apply(original, nil)
	if err != nil {
		t.Fatalf("re-apply failed: %v", err)
	}
	if len(report.Drifts) != 2 {
		t.Fatalf("expected two drifts (category + feed URL), got %+v", report.Drifts)
	}

	kinds := map[string]bool{}
	for _, drift := range report.Drifts {
		kinds[drift.Kind] = true
	}
	if !kinds[DriftManualCategoryEdit] || !kinds[DriftManualFeedEdit] {
		t.Fatalf("expected both drift kinds, got %+v", report.Drifts)
	}

	// No duplicate rows were created to compensate for the renames.
	if got := countRows(t, store, `SELECT count(*) FROM feeds WHERE user_id = $1`, alice.ID); got != 1 {
		t.Fatalf("the manually edited feed must remain the only feed, got %d", got)
	}
	if got := countRows(t, store, `SELECT count(*) FROM categories WHERE user_id = $1`, alice.ID); got != 2 {
		t.Fatalf("the renamed category and the All default must be the only categories, got %d", got)
	}
}
