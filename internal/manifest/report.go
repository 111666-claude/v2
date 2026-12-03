// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package manifest

import "fmt"

// Change kinds reported in a sync report.
const (
	ChangeCategoryCreated  = "category-created"
	ChangeCategoryUpdated  = "category-updated"
	ChangeCategorySkipped  = "category-skipped"
	ChangeCategoryAdopted  = "category-adopted"
	ChangeCategoryReleased = "category-released"
	ChangeFeedCreated      = "feed-created"
	ChangeFeedUpdated      = "feed-updated"
	ChangeFeedSkipped      = "feed-skipped"
	ChangeFeedAdopted      = "feed-adopted"
	ChangeFeedReleased     = "feed-released"
)

// Drift kinds explaining why a managed row was not updated automatically.
const (
	DriftManualCategoryEdit = "manual-category-edit"
	DriftManualFeedEdit     = "manual-feed-edit"
)

// Change describes a single outcome of the sync for one row.
type Change struct {
	// Kind is one of the Change* constants.
	Kind string `json:"kind"`

	// Username is the target user.
	Username string `json:"username"`

	// Category is the category title, for category and feed changes.
	Category string `json:"category,omitempty"`

	// FeedURL is the normalized feed URL, for feed changes. It never
	// contains userinfo because manifest feed URLs reject embedded
	// credentials at validation.
	FeedURL string `json:"feed_url,omitempty"`

	// Title is the row title.
	Title string `json:"title,omitempty"`
}

// Drift describes a managed row whose live value no longer matches both the
// stored desired state and the manifest because it was edited manually. The
// sync leaves it untouched and reports the drift.
type Drift struct {
	// Kind is one of the Drift* constants.
	Kind string `json:"kind"`

	// Username is the target user.
	Username string `json:"username"`

	// Category is the category title, when applicable.
	Category string `json:"category,omitempty"`

	// FeedURL is the normalized feed URL, when applicable.
	FeedURL string `json:"feed_url,omitempty"`

	// Title is the row title.
	Title string `json:"title,omitempty"`

	// Fields lists the managed attributes that differ from the manifest.
	Fields []string `json:"fields"`
}

// Report is the full outcome of a manifest sync. It is safe to log: it
// contains no credentials, and feed URLs are recorded in their normalized
// (userinfo-free) form.
type Report struct {
	// Changes lists every create/update/skip decision, in apply order.
	Changes []Change `json:"changes"`

	// Drifts lists managed rows that were left untouched due to manual edits.
	Drifts []Drift `json:"drifts"`
}

func newReport() *Report {
	return &Report{Changes: make([]Change, 0), Drifts: make([]Drift, 0)}
}

func (r *Report) addChange(kind, username, category, feedURL, title string) {
	r.Changes = append(r.Changes, Change{Kind: kind, Username: username, Category: category, FeedURL: feedURL, Title: title})
}

func (r *Report) addDrift(kind, username, category, feedURL, title string, fields []string) {
	r.Drifts = append(r.Drifts, Drift{Kind: kind, Username: username, Category: category, FeedURL: feedURL, Title: title, Fields: fields})
}

// Summary returns a one-line, credential-free summary suitable for logs.
func (r *Report) Summary() string {
	counts := map[string]int{}
	for _, change := range r.Changes {
		counts[change.Kind]++
	}
	return fmt.Sprintf("manifest sync: %d changes (%d created, %d updated, %d adopted, %d unchanged), %d manual drifts left untouched",
		len(r.Changes),
		counts[ChangeCategoryCreated]+counts[ChangeFeedCreated],
		counts[ChangeCategoryUpdated]+counts[ChangeFeedUpdated],
		counts[ChangeCategoryAdopted]+counts[ChangeFeedAdopted],
		counts[ChangeCategorySkipped]+counts[ChangeFeedSkipped],
		len(r.Drifts),
	)
}
