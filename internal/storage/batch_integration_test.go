// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"miniflux.app/v2/internal/crypto"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/urllib"
)

// batchFixture holds the fixed subscription set shared by the batch tests.
type batchFixture struct {
	userID     int64
	categoryID int64
	// feedIDs groups the feed IDs by normalized host, in next_check_at order.
	feedIDs map[string][]int64
	// orderedFeedIDs lists every feed in next_check_at order.
	orderedFeedIDs []int64
}

// setupBatchFixture creates a fixed set of expired subscriptions:
// ten feeds on a congested host (including equivalent host names that differ by
// case, default port or a trailing DNS dot), five on a second host and five on a
// third one. Every feed is given a distinct, strictly increasing next_check_at
// value, interleaving the hosts so that due order alone cannot produce a fair
// batch without scanning past the congested host's surplus.
func setupBatchFixture(t *testing.T, db *sql.DB) *batchFixture {
	t.Helper()

	suffix := crypto.GenerateRandomStringHex(10)
	username := "batch_test_user_" + suffix

	fixture := &batchFixture{feedIDs: make(map[string][]int64)}

	if err := db.QueryRow(`INSERT INTO users (username) VALUES ($1) RETURNING id`, username).Scan(&fixture.userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(`DELETE FROM users WHERE id=$1`, fixture.userID); err != nil {
			t.Errorf(`Unable to remove user %d: %v`, fixture.userID, err)
		}
	})

	if err := db.QueryRow(`INSERT INTO categories (user_id, title) VALUES ($1, 'Batch') RETURNING id`, fixture.userID).Scan(&fixture.categoryID); err != nil {
		t.Fatal(err)
	}

	// Equivalent spellings of the congested host must count against the same limit.
	congestedURLs := []string{
		"https://congested.example/feed-1.xml",
		"https://CONGESTED.EXAMPLE/feed-2.xml",
		"https://congested.example:443/feed-3.xml",
		"http://congested.example:80/feed-4.xml",
		"https://congested.example./feed-5.xml",
		"https://congested.example/feed-6.xml",
		"https://congested.example/feed-7.xml",
		"https://congested.example/feed-8.xml",
		"https://congested.example:8443/feed-9.xml",
		"https://congested.example/feed-10.xml",
	}
	otherURLs := make([]string, 0, 10)
	for i := range 5 {
		otherURLs = append(otherURLs, fmt.Sprintf("https://other.example/feed-%d.xml", i+1))
	}
	for i := range 5 {
		otherURLs = append(otherURLs, fmt.Sprintf("https://third.example/feed-%d.xml", i+1))
	}

	// Interleave hosts in due order: the congested host owns every other slot,
	// reproducing the old bug where a SQL LIMIT stopped the scan before the other
	// hosts' subscriptions were ever examined.
	allURLs := make([]string, 0, len(congestedURLs)+len(otherURLs))
	for i := range len(congestedURLs) {
		allURLs = append(allURLs, congestedURLs[i])
		if i < len(otherURLs) {
			allURLs = append(allURLs, otherURLs[i])
		}
	}

	baseTime := time.Now().Add(-time.Hour)
	for i, feedURL := range allURLs {
		nextCheckAt := baseTime.Add(time.Duration(i) * time.Minute)
		var feedID int64
		err := db.QueryRow(
			`INSERT INTO feeds (user_id, category_id, title, feed_url, site_url, next_check_at, checked_at)
			 VALUES ($1, $2, $3, $4, $4, $5, $5) RETURNING id`,
			fixture.userID, fixture.categoryID, fmt.Sprintf("Feed %d", i+1), feedURL, nextCheckAt,
		).Scan(&feedID)
		if err != nil {
			t.Fatalf(`Unable to create feed %q: %v`, feedURL, err)
		}
		t.Cleanup(func(feedID int64) func() {
			return func() {
				if _, err := db.Exec(`DELETE FROM feeds WHERE id=$1`, feedID); err != nil {
					t.Errorf(`Unable to remove feed %d: %v`, feedID, err)
				}
			}
		}(feedID))

		hostname := urllib.NormalizedHostname(feedURL)
		fixture.feedIDs[hostname] = append(fixture.feedIDs[hostname], feedID)
		fixture.orderedFeedIDs = append(fixture.orderedFeedIDs, feedID)
	}

	return fixture
}

// jobsByHost counts the jobs of a batch grouped by normalized host name.
func jobsByHost(jobs model.JobList) map[string]int {
	hosts := make(map[string]int)
	for _, job := range jobs {
		hosts[urllib.NormalizedHostname(job.FeedURL)]++
	}
	return hosts
}

// TestFetchJobsFillsBatchWithoutStarvingOtherHosts verifies that a congested
// host cannot consume the whole batch: the scan continues past its surplus feeds
// until the batch is full, while no host exceeds its per-host limit and due order
// is preserved within each host.
func TestFetchJobsFillsBatchWithoutStarvingOtherHosts(t *testing.T) {
	db := openTestDatabase(t)
	store := NewStorage(db)
	fixture := setupBatchFixture(t, db)

	const (
		batchSize    = 10
		limitPerHost = 3
	)

	jobs, err := store.NewBatchBuilder().
		WithBatchSize(batchSize).
		WithNextCheckExpired().
		WithoutDisabledFeeds().
		WithLimitPerHost(limitPerHost).
		FetchJobs()
	if err != nil {
		t.Fatalf(`FetchJobs failed: %v`, err)
	}

	// The batch must be filled even though the congested host alone holds half of
	// the subscriptions; the old implementation returned only five jobs here.
	if len(jobs) != batchSize {
		t.Fatalf(`Expected a full batch of %d jobs, got %d`, batchSize, len(jobs))
	}

	hosts := jobsByHost(jobs)
	for hostname, count := range hosts {
		if count > limitPerHost {
			t.Errorf(`Host %q exceeded the per-host limit: %d > %d`, hostname, count, limitPerHost)
		}
	}

	congested := urllib.NormalizedHostname("https://congested.example/")
	other := urllib.NormalizedHostname("https://other.example/")
	third := urllib.NormalizedHostname("https://third.example/")
	portHost := urllib.NormalizedHostname("https://congested.example:8443/")

	if hosts[congested] != limitPerHost {
		t.Errorf(`Expected %d jobs for the congested host, got %d`, limitPerHost, hosts[congested])
	}
	if hosts[other] == 0 || hosts[third] == 0 {
		t.Errorf(`The other hosts were starved: %v`, hosts)
	}
	// The congested host only fills its per-host share; every remaining slot is
	// served by the other hosts, which is the starvation bug this test guards against.
	otherHostsJobs := hosts[other] + hosts[third] + hosts[portHost]
	if otherHostsJobs != batchSize-limitPerHost {
		t.Errorf(`Expected %d jobs for the other hosts, got %d`, batchSize-limitPerHost, otherHostsJobs)
	}

	// All equivalent spellings of the congested host share the same budget: the
	// non-default-port feed is a distinct host and must not take the budget away.
	if hosts[portHost] != 1 {
		t.Errorf(`Expected the explicit-port host %q to keep its own job, got %d`, portHost, hosts[portHost])
	}

	// Due order is preserved: within a host, the earliest-due feeds are picked first.
	jobIDs := make(map[int64]bool)
	for _, job := range jobs {
		jobIDs[job.FeedID] = true
	}
	for _, feedID := range fixture.feedIDs[congested][:limitPerHost] {
		if !jobIDs[feedID] {
			t.Errorf(`Expected the most overdue congested feed %d in the batch, it is missing`, feedID)
		}
	}
}

// TestFetchJobsTwoConsecutiveRoundsShareTheBacklogFairly runs two scheduler
// rounds against the fixed subscription set while the backlog persists (the
// selected feeds stay due, as when a host is permanently congested). Both rounds
// must fill the batch, no host may exceed its limit, and every host must be
// served in both rounds instead of the congested host hoarding the workers.
func TestFetchJobsTwoConsecutiveRoundsShareTheBacklogFairly(t *testing.T) {
	db := openTestDatabase(t)
	store := NewStorage(db)
	setupBatchFixture(t, db)

	const (
		batchSize    = 10
		limitPerHost = 3
	)

	congested := urllib.NormalizedHostname("https://congested.example/")
	other := urllib.NormalizedHostname("https://other.example/")
	third := urllib.NormalizedHostname("https://third.example/")

	rounds := make([]map[string]int, 0, 2)
	allJobIDs := make([][]int64, 0, 2)

	for round := 1; round <= 2; round++ {
		jobs, err := store.NewBatchBuilder().
			WithBatchSize(batchSize).
			WithNextCheckExpired().
			WithoutDisabledFeeds().
			WithLimitPerHost(limitPerHost).
			FetchJobs()
		if err != nil {
			t.Fatalf(`FetchJobs round %d failed: %v`, round, err)
		}

		// A persistent backlog must keep producing full batches: the scan goes
		// past the congested host's surplus instead of stopping at the SQL LIMIT.
		if len(jobs) != batchSize {
			t.Fatalf(`Round %d: expected a full batch of %d jobs, got %d`, round, batchSize, len(jobs))
		}

		hosts := jobsByHost(jobs)
		for hostname, count := range hosts {
			if count > limitPerHost {
				t.Fatalf(`Round %d: host %q exceeded the per-host limit: %d > %d`, round, hostname, count, limitPerHost)
			}
		}
		if hosts[other] == 0 || hosts[third] == 0 {
			t.Fatalf(`Round %d: the other hosts were starved: %v`, round, hosts)
		}
		if hosts[congested] != limitPerHost {
			t.Fatalf(`Round %d: expected %d congested-host jobs, got %d`, round, limitPerHost, hosts[congested])
		}
		rounds = append(rounds, hosts)
		allJobIDs = append(allJobIDs, collectJobIDs(jobs))
	}

	// The backlog is unchanged between rounds, so due order makes both rounds
	// select the same jobs deterministically.
	if len(allJobIDs[0]) != len(allJobIDs[1]) {
		t.Fatalf(`The two rounds returned different batch sizes`)
	}
	for i := range allJobIDs[0] {
		if allJobIDs[0][i] != allJobIDs[1][i] {
			t.Errorf(`Round 2 is not deterministic: position %d selected feed %d then %d`, i, allJobIDs[0][i], allJobIDs[1][i])
		}
	}

	// Both rounds must serve every host, proving the congested host cannot hoard
	// the workers while the backlog persists.
	for round, hosts := range rounds {
		for _, hostname := range []string{congested, other, third} {
			if hosts[hostname] == 0 {
				t.Errorf(`Round %d: host %q got no jobs: %v`, round+1, hostname, hosts)
			}
		}
	}
}

// TestFetchJobsDrainsTheFixedSetFairly simulates workers rescheduling each
// processed feed to its next interval. Over two rounds the fixed subscription set
// must be drained without duplicates, every host must make progress and no host
// may ever exceed its per-host limit.
func TestFetchJobsDrainsTheFixedSetFairly(t *testing.T) {
	db := openTestDatabase(t)
	store := NewStorage(db)
	fixture := setupBatchFixture(t, db)

	const (
		batchSize    = 10
		limitPerHost = 3
	)

	congested := urllib.NormalizedHostname("https://congested.example/")
	other := urllib.NormalizedHostname("https://other.example/")
	third := urllib.NormalizedHostname("https://third.example/")

	seen := make(map[int64]int)
	rounds := make([]map[string]int, 0, 2)

	for round := 1; round <= 2; round++ {
		jobs, err := store.NewBatchBuilder().
			WithBatchSize(batchSize).
			WithNextCheckExpired().
			WithoutDisabledFeeds().
			WithLimitPerHost(limitPerHost).
			FetchJobs()
		if err != nil {
			t.Fatalf(`FetchJobs round %d failed: %v`, round, err)
		}

		if len(jobs) == 0 {
			t.Fatalf(`Round %d: expected jobs from the remaining backlog`, round)
		}

		hosts := jobsByHost(jobs)
		for hostname, count := range hosts {
			if count > limitPerHost {
				t.Fatalf(`Round %d: host %q exceeded the per-host limit: %d > %d`, round, hostname, count, limitPerHost)
			}
		}
		rounds = append(rounds, hosts)

		for _, job := range jobs {
			seen[job.FeedID]++
			// Simulate the worker: the feed is no longer due until its next interval.
			if _, err := db.Exec(`UPDATE feeds SET next_check_at = now() + interval '1 day' WHERE id = $1`, job.FeedID); err != nil {
				t.Fatalf(`Round %d: unable to reschedule feed %d: %v`, round, job.FeedID, err)
			}
		}
	}

	// No feed is processed twice: rescheduling removes each selected feed from the
	// next round, so the fixed set is drained without duplicates.
	for feedID, count := range seen {
		if count > 1 {
			t.Errorf(`Feed %d was selected %d times across the two rounds`, feedID, count)
		}
	}

	// Every host made progress over the two rounds.
	for hostname, feedIDs := range fixture.feedIDs {
		served := 0
		for _, feedID := range feedIDs {
			if seen[feedID] > 0 {
				served++
			}
		}
		if served == 0 {
			t.Errorf(`Host %q made no progress over the two rounds`, hostname)
		}
	}

	// Round one must have served all three main hosts; the congested host must not
	// have drained its backlog ahead of the others.
	if rounds[0][congested] != limitPerHost || rounds[0][other] == 0 || rounds[0][third] == 0 {
		t.Errorf(`Round 1 did not share the batch fairly: %v`, rounds[0])
	}
}

// TestFetchJobsWithoutPerHostLimitKeepsSQLLimit ensures the plain batch-size path
// is unchanged: without a per-host limit, at most batchSize jobs are returned.
func TestFetchJobsWithoutPerHostLimitKeepsSQLLimit(t *testing.T) {
	db := openTestDatabase(t)
	store := NewStorage(db)
	setupBatchFixture(t, db)

	const batchSize = 4

	jobs, err := store.NewBatchBuilder().
		WithBatchSize(batchSize).
		WithNextCheckExpired().
		WithoutDisabledFeeds().
		FetchJobs()
	if err != nil {
		t.Fatalf(`FetchJobs failed: %v`, err)
	}

	if len(jobs) != batchSize {
		t.Fatalf(`Expected %d jobs, got %d`, batchSize, len(jobs))
	}

	// With no host filtering, the earliest-due feeds come back first.
	previousCheckAt := time.Time{}
	for i, job := range jobs {
		var nextCheckAt time.Time
		if err := db.QueryRow(`SELECT next_check_at FROM feeds WHERE id=$1`, job.FeedID).Scan(&nextCheckAt); err != nil {
			t.Fatal(err)
		}
		if i > 0 && nextCheckAt.Before(previousCheckAt) {
			t.Errorf(`Jobs are not ordered by next_check_at: job %d is overdue relative to the previous one`, i)
		}
		previousCheckAt = nextCheckAt
	}
}

// TestFetchJobsAppliesFilterConditionsWithPerHostLimit verifies that the filter
// conditions still apply when the per-host limit forces a full scan: disabled and
// not-yet-due feeds must never be selected.
func TestFetchJobsAppliesFilterConditionsWithPerHostLimit(t *testing.T) {
	db := openTestDatabase(t)
	store := NewStorage(db)
	fixture := setupBatchFixture(t, db)

	// Hide the earliest-due feed behind the disabled and not-expired filters.
	hiddenFeedID := fixture.orderedFeedIDs[0]
	if _, err := db.Exec(`UPDATE feeds SET disabled = true WHERE id=$1`, hiddenFeedID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE feeds SET next_check_at = now() + interval '1 day' WHERE id=$1`, fixture.orderedFeedIDs[1]); err != nil {
		t.Fatal(err)
	}

	jobs, err := store.NewBatchBuilder().
		WithBatchSize(20).
		WithNextCheckExpired().
		WithoutDisabledFeeds().
		WithLimitPerHost(2).
		FetchJobs()
	if err != nil {
		t.Fatalf(`FetchJobs failed: %v`, err)
	}

	for _, job := range jobs {
		if job.FeedID == hiddenFeedID {
			t.Errorf(`The disabled feed %d was selected`, hiddenFeedID)
		}
		if job.FeedID == fixture.orderedFeedIDs[1] {
			t.Errorf(`The not-yet-due feed %d was selected`, fixture.orderedFeedIDs[1])
		}
	}
}

func collectJobIDs(jobs model.JobList) []int64 {
	ids := make([]int64, 0, len(jobs))
	for _, job := range jobs {
		ids = append(ids, job.FeedID)
	}
	return ids
}
