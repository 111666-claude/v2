// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"errors"
	"testing"

	miniflux "miniflux.app/v2/client"
	"miniflux.app/v2/internal/http/server/servertest"
)

// TestFeedKeepArticlesEndpointRoundTrip verifies the per-feed retention count
// is accepted on creation, returned by the feed endpoint, updated via PATCH
// (including the explicit 0 that disables count-based cleanup) and rejected
// when negative.
func TestFeedKeepArticlesEndpointRoundTrip(t *testing.T) {
	t.Parallel()

	fixture := servertest.NewFeedFixture(t)
	client, _ := newRegularUser(t)

	category, err := client.CreateCategory("Retention category")
	if err != nil {
		t.Fatal(err)
	}

	feedID, err := client.CreateFeed(&miniflux.FeedCreationRequest{
		FeedURL:      fixture.FeedURL,
		CategoryID:   category.ID,
		KeepArticles: 42,
	})
	if err != nil {
		t.Fatalf(`Unable to create feed with keep_articles: %v`, err)
	}

	feed, err := client.Feed(feedID)
	if err != nil {
		t.Fatalf(`Unable to get feed: %v`, err)
	}
	if feed.KeepArticles != 42 {
		t.Fatalf(`Created feed KeepArticles = %d, want 42`, feed.KeepArticles)
	}

	// Updating to 0 must persist the explicit "no count limit" value rather
	// than being treated as "field omitted".
	zero := 0
	updated, err := client.UpdateFeed(feedID, &miniflux.FeedModificationRequest{
		KeepArticles: &zero,
	})
	if err != nil {
		t.Fatalf(`Unable to disable keep_articles: %v`, err)
	}
	if updated.KeepArticles != 0 {
		t.Fatalf(`Updated feed KeepArticles = %d, want 0`, updated.KeepArticles)
	}

	feed, err = client.Feed(feedID)
	if err != nil {
		t.Fatalf(`Unable to re-get feed: %v`, err)
	}
	if feed.KeepArticles != 0 {
		t.Fatalf(`Persisted KeepArticles = %d, want 0`, feed.KeepArticles)
	}

	// A positive value can be set again after disabling.
	limit := 100
	updated, err = client.UpdateFeed(feedID, &miniflux.FeedModificationRequest{
		KeepArticles: &limit,
	})
	if err != nil {
		t.Fatalf(`Unable to set keep_articles again: %v`, err)
	}
	if updated.KeepArticles != 100 {
		t.Fatalf(`Updated feed KeepArticles = %d, want 100`, updated.KeepArticles)
	}

	negative := -1
	if _, err := client.UpdateFeed(feedID, &miniflux.FeedModificationRequest{
		KeepArticles: &negative,
	}); !errors.Is(err, miniflux.ErrBadRequest) {
		t.Fatalf(`Negative keep_articles should be rejected with 400, got %v`, err)
	}
}
