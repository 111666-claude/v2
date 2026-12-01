// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/lib/pq"

	"miniflux.app/v2/internal/model"
)

// errInjectedSecondStep is returned by the failing driver to simulate the
// second persistence step breaking after the first one has run.
var errInjectedSecondStep = errors.New("injected failure on the second persistence step")

var registerFailingDriverOnce sync.Once

// failingDriver wraps the lib/pq driver and hands out connections whose Exec
// calls can be made to fail, so a test can simulate a database error on a
// specific statement without relying on statement ordering luck.
type failingDriver struct {
	underlying driver.Driver
}

func (d *failingDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.underlying.Open(name)
	if err != nil {
		return nil, err
	}
	return &failingConn{Conn: conn}, nil
}

type failingConn struct {
	driver.Conn

	mu                 sync.Mutex
	execCount          int
	failOnExecNumber   int
	matchingQueryParts []string
}

// failNextMatchingExec makes the n-th Exec whose query contains every part of
// queryParts return errInjectedSecondStep. A non-positive n disables the fault.
func (c *failingConn) failNextMatchingExec(n int, queryParts ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.execCount = 0
	c.failOnExecNumber = n
	c.matchingQueryParts = queryParts
}

func (c *failingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if preparer, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return preparer.PrepareContext(ctx, query)
	}
	return c.Conn.Prepare(query)
}

func (c *failingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.mu.Lock()
	c.execCount++
	shouldFail := c.failOnExecNumber > 0 && c.execCount == c.failOnExecNumber
	for _, part := range c.matchingQueryParts {
		if !strings.Contains(query, part) {
			shouldFail = false
			break
		}
	}
	c.mu.Unlock()

	if shouldFail {
		return nil, errInjectedSecondStep
	}

	execer, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return execer.ExecContext(ctx, query, args)
}

// newFailingStorage opens the migrated test database through the fault-
// injecting driver on a single connection, so every statement of a transaction
// goes through the same wrapped connection and the Exec counter stays
// deterministic. Temporary tables keep the test data isolated and auto-cleaned.
func newFailingStorage(t *testing.T) (*Storage, *failingConn) {
	t.Helper()

	if testDatabaseURL == "" {
		t.Skip(skipIntegrationTestsMessage)
	}

	registerFailingDriverOnce.Do(func() {
		sql.Register("postgres-failing", &failingDriver{underlying: pq.Driver{}})
	})

	db, err := sql.Open("postgres-failing", testDatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)

	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var failing *failingConn
	if err := conn.Raw(func(driverConn any) error {
		var ok bool
		failing, ok = driverConn.(*failingConn)
		if !ok {
			t.Fatalf("test driver connection has type %T, want *failingConn", driverConn)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	conn.Close()

	if _, err := db.Exec(`
		SET TIME ZONE 'UTC';
		CREATE TEMP TABLE users (LIKE users INCLUDING DEFAULTS);
		CREATE TEMP TABLE categories (LIKE categories INCLUDING DEFAULTS);
		CREATE TEMP TABLE feeds (LIKE feeds INCLUDING DEFAULTS);
		CREATE TEMP TABLE entries (LIKE entries INCLUDING DEFAULTS);

		INSERT INTO users (id, username) VALUES (1, 'atomic-user'), (2, 'atomic-other-user');
		INSERT INTO categories (id, user_id, title, hide_globally) VALUES
			(10, 1, 'Atomic category', false),
			(20, 2, 'Other category', false);
		INSERT INTO feeds (id, user_id, category_id, title, feed_url, site_url, hide_globally) VALUES
			(11, 1, 10, 'Atomic feed', 'https://example.org/11', 'https://example.org', false),
			(12, 2, 20, 'Other feed', 'https://example.org/12', 'https://example.org', false);
		INSERT INTO entries (id, user_id, feed_id, hash, title, url, author, content, status, starred,
			published_at, created_at, changed_at, document_vectors, tags) VALUES
			(101, 1, 11, '101', 'First entry', 'https://example.org/101', '', '', 'unread', false,
				'2025-01-01', '2025-01-01', '2025-01-01', to_tsvector(''), ARRAY[]::text[]),
			(102, 1, 11, '102', 'Second entry', 'https://example.org/102', '', '', 'unread', false,
				'2025-01-02', '2025-01-02', '2025-01-02', to_tsvector(''), ARRAY[]::text[]),
			(201, 2, 12, '201', 'Other user entry', 'https://example.org/201', '', '', 'unread', false,
				'2025-01-01', '2025-01-01', '2025-01-01', to_tsvector(''), ARRAY[]::text[]);
	`); err != nil {
		t.Fatal(err)
	}

	return NewStorage(db), failing
}

func entryState(t *testing.T, store *Storage, entryID int64) (status string, starred bool) {
	t.Helper()
	if err := store.db.QueryRow(`SELECT status, starred FROM entries WHERE id=$1`, entryID).Scan(&status, &starred); err != nil {
		t.Fatal(err)
	}
	return status, starred
}

// TestSetEntriesStatusAndStarredStateRollsBackWhenSecondStepFails proves the
// atomicity requirement: with both fields in one request, an injected failure
// on the second (starred) UPDATE must roll back the first (status) UPDATE, so
// no entry is left half-updated.
func TestSetEntriesStatusAndStarredStateRollsBackWhenSecondStepFails(t *testing.T) {
	store, failing := newFailingStorage(t)

	const userID int64 = 1
	entryIDs := []int64{101, 102}
	starred := true

	// Sanity check: both entries start unread and unstarred.
	for _, entryID := range entryIDs {
		status, isStarred := entryState(t, store, entryID)
		if status != model.EntryStatusUnread || isStarred {
			t.Fatalf(`entry %d starts in an unexpected state: status=%q starred=%v`, entryID, status, isStarred)
		}
	}

	// Fail the second UPDATE of the transaction, which is the starred-state one.
	failing.failNextMatchingExec(2, "UPDATE", "entries", "starred")

	err := store.SetEntriesStatusAndStarredState(userID, entryIDs, model.EntryStatusRead, &starred)
	if err == nil || !strings.Contains(err.Error(), errInjectedSecondStep.Error()) {
		t.Fatalf(`expected the injected second-step error, got %v`, err)
	}

	// The whole transaction must have rolled back: the status change is gone too.
	for _, entryID := range entryIDs {
		status, isStarred := entryState(t, store, entryID)
		if status != model.EntryStatusUnread {
			t.Errorf(`entry %d was left with status %q after rollback, want %q`, entryID, status, model.EntryStatusUnread)
		}
		if isStarred {
			t.Errorf(`entry %d was left starred after rollback, want unstarred`, entryID)
		}
	}
}

// TestSetEntriesStatusAndStarredStateCommitsBothChanges is the non-failing
// control: when the second step succeeds both changes are committed together.
func TestSetEntriesStatusAndStarredStateCommitsBothChanges(t *testing.T) {
	store, failing := newFailingStorage(t)

	const userID int64 = 1
	starred := true
	failing.failNextMatchingExec(0)

	if err := store.SetEntriesStatusAndStarredState(userID, []int64{101, 102}, model.EntryStatusRead, &starred); err != nil {
		t.Fatalf(`the combined update should commit when both steps succeed: %v`, err)
	}

	for _, entryID := range []int64{101, 102} {
		status, isStarred := entryState(t, store, entryID)
		if status != model.EntryStatusRead || !isStarred {
			t.Errorf(`entry %d should be read and starred, got status=%q starred=%v`, entryID, status, isStarred)
		}
	}
}

// TestSetEntriesStatusAndStarredStateIsolatesUsers verifies that IDs belonging
// to another user are never touched, even when mixed into the same request.
func TestSetEntriesStatusAndStarredStateIsolatesUsers(t *testing.T) {
	store, failing := newFailingStorage(t)

	const userID int64 = 1
	starred := true
	failing.failNextMatchingExec(0)

	// 201 belongs to user 2 and must be ignored by the user-scoped statements.
	if err := store.SetEntriesStatusAndStarredState(userID, []int64{101, 201}, model.EntryStatusRead, &starred); err != nil {
		t.Fatalf(`the combined update should not fail on a foreign entry ID: %v`, err)
	}

	if status, isStarred := entryState(t, store, 101); status != model.EntryStatusRead || !isStarred {
		t.Errorf(`own entry 101 should be read and starred, got status=%q starred=%v`, status, isStarred)
	}

	if status, isStarred := entryState(t, store, 201); status != model.EntryStatusUnread || isStarred {
		t.Errorf(`foreign entry 201 must stay untouched, got status=%q starred=%v`, status, isStarred)
	}
}

// TestSetEntriesStatusAndStarredStateNormalizesIDs covers the empty-ID and
// duplicate-ID boundaries: zeros are dropped, duplicates update once, and an
// all-zero list is a no-op rather than an error.
func TestSetEntriesStatusAndStarredStateNormalizesIDs(t *testing.T) {
	store, failing := newFailingStorage(t)
	failing.failNextMatchingExec(0)

	const userID int64 = 1
	starred := true

	// All-zero list: nothing to update, the call succeeds and changes nothing.
	if err := store.SetEntriesStatusAndStarredState(userID, []int64{0, 0}, model.EntryStatusRead, &starred); err != nil {
		t.Fatalf(`an all-zero ID list should be a no-op, got %v`, err)
	}
	if status, isStarred := entryState(t, store, 101); status != model.EntryStatusUnread || isStarred {
		t.Errorf(`no entry should change with an all-zero ID list, got status=%q starred=%v`, status, isStarred)
	}

	// Zeros mixed with real IDs are dropped; the duplicated real ID updates once.
	if err := store.SetEntriesStatusAndStarredState(userID, []int64{0, 101, 101, 0}, model.EntryStatusRead, &starred); err != nil {
		t.Fatalf(`zeros and duplicates should be handled without error, got %v`, err)
	}
	if status, isStarred := entryState(t, store, 101); status != model.EntryStatusRead || !isStarred {
		t.Errorf(`entry 101 should be read and starred after de-duplicated update, got status=%q starred=%v`, status, isStarred)
	}
}

// TestSetEntriesStatusAndStarredStateSingleFieldKeepsLegacyBehavior checks that
// requests carrying only one of the two fields behave like the legacy single
// purpose methods and leave the other column untouched.
func TestSetEntriesStatusAndStarredStateSingleFieldKeepsLegacyBehavior(t *testing.T) {
	store, failing := newFailingStorage(t)
	failing.failNextMatchingExec(0)

	const userID int64 = 1

	if err := store.SetEntriesStatusAndStarredState(userID, []int64{101}, model.EntryStatusRead, nil); err != nil {
		t.Fatalf(`status-only update failed: %v`, err)
	}
	if status, isStarred := entryState(t, store, 101); status != model.EntryStatusRead || isStarred {
		t.Errorf(`status-only request should change only status, got status=%q starred=%v`, status, isStarred)
	}

	starred := true
	if err := store.SetEntriesStatusAndStarredState(userID, []int64{102}, "", &starred); err != nil {
		t.Fatalf(`starred-only update failed: %v`, err)
	}
	if status, isStarred := entryState(t, store, 102); status != model.EntryStatusUnread || !isStarred {
		t.Errorf(`starred-only request should change only starred, got status=%q starred=%v`, status, isStarred)
	}
}
