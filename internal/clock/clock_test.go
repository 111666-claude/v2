// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package clock

import (
	"sync"
	"testing"
	"time"
)

func TestFixedClock(t *testing.T) {
	start := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	clock := NewFixed(start)

	if got := clock.Now(); !got.Equal(start) {
		t.Fatalf("Unexpected time: got %v, want %v", got, start)
	}

	later := start.Add(24 * time.Hour)
	clock.Set(later)
	if got := clock.Now(); !got.Equal(later) {
		t.Fatalf("Unexpected time after Set: got %v, want %v", got, later)
	}
}

func TestFixedClockConcurrentAccess(t *testing.T) {
	clock := NewFixed(time.Unix(0, 0))

	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			clock.Set(time.Unix(int64(i), 0))
		}(i)
		go func() {
			defer wg.Done()
			_ = clock.Now()
		}()
	}
	wg.Wait()
}

func TestSystemClock(t *testing.T) {
	before := time.Now()
	now := System{}.Now()
	after := time.Now()

	if now.Before(before) || now.After(after) {
		t.Fatalf("System clock returned %v, outside [%v, %v]", now, before, after)
	}
}
