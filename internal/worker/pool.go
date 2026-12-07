// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package worker // import "miniflux.app/v2/internal/worker"

import (
	"sync"

	"miniflux.app/v2/internal/hostbackoff"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// Pool manages a set of background workers that process feed refresh jobs.
type Pool struct {
	queue        chan model.Job
	shutdown     chan struct{}
	shutdownOnce sync.Once
	wg           sync.WaitGroup
	backoff      *hostbackoff.Tracker
}

// Push sends a list of jobs to the queue.
// Jobs pushed after Shutdown are discarded.
func (p *Pool) Push(jobs model.JobList) {
	for _, job := range jobs {
		select {
		case p.queue <- job:
		case <-p.shutdown:
			return
		}
	}
}

// Shutdown stops accepting new jobs and waits for all workers to finish their current jobs.
func (p *Pool) Shutdown() {
	p.shutdownOnce.Do(func() {
		close(p.shutdown)
	})
	p.wg.Wait()
}

// Backoff returns the shared host-level backoff tracker used by the pool
// workers. Handlers that refresh feeds outside the pool can report their
// responses to the same tracker. It is safe to call on a nil pool.
func (p *Pool) Backoff() *hostbackoff.Tracker {
	if p == nil {
		return nil
	}
	return p.backoff
}

// NewPool creates a pool of background workers with a default real-clock
// host backoff tracker.
func NewPool(store *storage.Storage, nbWorkers int) *Pool {
	return NewPoolWithTracker(store, nbWorkers, nil)
}

// NewPoolWithTracker creates a pool whose workers share the given host backoff
// tracker. A nil tracker starts a default tracker using the real clock.
// The same tracker is passed to RefreshFeed so 429 responses arm it and
// successful responses release it.
func NewPoolWithTracker(store *storage.Storage, nbWorkers int, tracker *hostbackoff.Tracker) *Pool {
	if tracker == nil {
		tracker = hostbackoff.NewTracker()
	}

	workerPool := &Pool{
		queue:    make(chan model.Job),
		shutdown: make(chan struct{}),
		backoff:  tracker,
	}

	for i := range nbWorkers {
		workerPool.wg.Add(1)
		w := &worker{
			id:      i,
			store:   store,
			backoff: tracker,
			refresh: defaultRefresh,
		}
		go w.Run(workerPool.queue, workerPool.shutdown, &workerPool.wg)
	}

	return workerPool
}
