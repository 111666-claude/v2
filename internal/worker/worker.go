// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package worker // import "miniflux.app/v2/internal/worker"

import (
	"log/slog"
	"sync"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/hostbackoff"
	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/metric"
	"miniflux.app/v2/internal/model"
	feedHandler "miniflux.app/v2/internal/reader/handler"
	"miniflux.app/v2/internal/storage"
)

// RefreshFunc refreshes a single feed job. The production implementation is
// feedHandler.RefreshFeed; tests may substitute a deterministic processor.
// The shared host backoff tracker is passed so the refresh path can arm and
// release host-level backoff from the observed HTTP response.
type RefreshFunc func(store *storage.Storage, userID, feedID int64, forceRefresh bool, backoff *hostbackoff.Tracker) *locale.LocalizedErrorWrapper

type worker struct {
	id      int
	store   *storage.Storage
	backoff *hostbackoff.Tracker
	refresh RefreshFunc
}

// Run processes feed refresh jobs from the channel until the pool is shut down.
func (w *worker) Run(c <-chan model.Job, shutdown <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()

	slog.Debug("Worker started",
		slog.Int("worker_id", w.id),
	)

	for {
		var job model.Job
		select {
		case <-shutdown:
			return
		case job = <-c:
		}

		slog.Debug("Job received by worker",
			slog.Int("worker_id", w.id),
			slog.Int64("user_id", job.UserID),
			slog.Int64("feed_id", job.FeedID),
			slog.String("feed_url", job.FeedURL),
		)

		startTime := time.Now()
		_, localizedError := w.handleJob(job)

		if config.Opts != nil && config.Opts.HasMetricsCollector() {
			status := metric.StatusSuccess
			if localizedError != nil {
				status = metric.StatusError
			}
			metric.BackgroundFeedRefreshDuration.WithLabelValues(status).Observe(time.Since(startTime).Seconds())
		}
	}
}

// handleJob applies the host-level backoff gate and then refreshes the feed.
// It returns true when the job was skipped because its host is in backoff,
// together with the refresh error (nil for skipped jobs).
//
// The gate reads the Tracker shared by every worker, so a 429 returned by one
// subscription of a host pauses all other subscriptions of that same host
// for the bounded backoff window. Jobs for hosts without an active backoff
// are processed normally.
func (w *worker) handleJob(job model.Job) (skipped bool, localizedError *locale.LocalizedErrorWrapper) {
	if w.backoff != nil {
		host := hostbackoff.Key(job.FeedURL)
		if w.backoff.IsBlocked(host) {
			slog.Debug("Skipping feed job: host is in rate-limit backoff",
				slog.Int("worker_id", w.id),
				slog.Int64("feed_id", job.FeedID),
				slog.String("feed_host", host),
				slog.Duration("backoff_remaining", w.backoff.Remaining(host)),
			)
			return true, nil
		}
	}

	localizedError = w.refresh(w.store, job.UserID, job.FeedID, false, w.backoff)
	return false, localizedError
}

// defaultRefresh is the production feed refresh implementation.
var defaultRefresh RefreshFunc = feedHandler.RefreshFeed
