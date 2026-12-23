// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package postgres

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func keywordTargetingLockHolders(ctx context.Context, t *testing.T, pool *pgxpool.Pool, scope string) int {
	t.Helper()
	var n int
	err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks
		WHERE locktype = 'advisory' AND objsubid = 2 AND granted
		  AND classid::bigint = ($1::int4::bigint & 4294967295)
		  AND objid::bigint = ($2::int4::bigint & 4294967295)`, keywordTargetingLockClass, keywordTargetingLockKey(scope)).Scan(&n)
	if err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	return n
}

// A try-lock that FAILS AFTER Postgres granted the lock (the error is raised once
// pg_try_advisory_lock has run, and a session lock survives the statement's abort) must not hand
// that session back to the pool: the connection is destroyed, so Postgres drops the lock with it,
// and the refusal is a lock failure — not "in progress", not a held lock.
func TestLiveKeywordTargetingWriteLock_FailedTryLockDestroysTheConnection(t *testing.T) {
	ctx := context.Background()
	pool := liveTestPool(t)
	const fn = "kwt_lock_inject_failure"
	if _, err := pool.Exec(ctx, `CREATE OR REPLACE FUNCTION `+fn+`(granted boolean) RETURNS boolean
		LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected after the lock'; END $$`); err != nil {
		t.Fatalf("create the failure function: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS `+fn+`(boolean)`) })

	scope := "reddit/kwt-destroy-" + time.Now().Format("150405.000000000") + "/ad_groups/t5_ag"
	l := NewKeywordTargetingWriteLockWithWait(&Pool{Pool: pool}, time.Second, 20*time.Millisecond)
	l.lockSQL = "SELECT " + fn + "(pg_try_advisory_lock($1, $2))"
	_, err := l.Lock(ctx, scope)
	if err == nil || errors.Is(err, domain.ErrKeywordTargetingWriteInProgress) {
		t.Fatalf("Lock with the injected failure: err = %v, want the try-lock's failure", err)
	}

	// Had the session gone back to the pool it would still be alive, holding the lock granted inside
	// the failed statement. Destroyed, Postgres drops that lock as its backend exits, and pgxpool
	// finishes destroying the released resource, both a moment after the close.
	deadline := time.Now().Add(5 * time.Second)
	for keywordTargetingLockHolders(ctx, t, pool, scope) != 0 || pool.Stat().AcquiredConns() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("after the failed try: %d holders of the lock granted inside the failed statement, %d connections checked out — its session was not destroyed",
				keywordTargetingLockHolders(ctx, t, pool, scope), pool.Stat().AcquiredConns())
		}
		time.Sleep(10 * time.Millisecond)
	}
	l.lockSQL = keywordTargetingLockSQL
	unlock, err := l.Lock(ctx, scope)
	if err != nil {
		t.Fatalf("Lock after the failure: %v", err)
	}
	unlock.Release()
}

// waitForKeywordTargetingLockState polls until scope's lock has want holders and no connection is
// checked out of pool (when free), failing after 5s. Release is asynchronous on the cooldown
// paths, and Postgres drops a destroyed session's lock only as its backend exits.
func waitForKeywordTargetingLockState(ctx context.Context, t *testing.T, pool *pgxpool.Pool, scope string, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		n := keywordTargetingLockHolders(ctx, t, pool, scope)
		acquired := pool.Stat().AcquiredConns()
		if n == want && (want != 0 || acquired == 0) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("scope %s: %d holders (want %d), %d connections checked out", scope, n, want, acquired)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A hold kept after an UNCONFIRMED write stays held, detached from the request, until its cooldown
// ends; a later Release ends it early; and process shutdown (StopCooldownsForShutdown — what
// Container.Close calls before closing the pool) releases a cooling hold at once and returns its
// connection, so it can neither outlive the process's orderly close nor block pgxpool.Close.
func TestLiveKeywordTargetingWriteLock_CooldownHoldAndShutdown(t *testing.T) {
	resetCooldownState(t)
	t.Cleanup(func() { resetCooldownState(t) })
	ctx := context.Background()
	pool := liveTestPool(t)
	l := NewKeywordTargetingWriteLockWithWait(&Pool{Pool: pool}, 50*time.Millisecond, 10*time.Millisecond)
	suffix := time.Now().Format("150405.000000000")

	t.Run("held through the cooldown, then released", func(t *testing.T) {
		scope := "reddit/kwt-cool-" + suffix + "/ad_groups/t5_a"
		reqCtx, cancel := context.WithCancel(ctx)
		hold, err := l.Lock(reqCtx, scope)
		if err != nil {
			t.Fatalf("Lock: %v", err)
		}
		hold.ReleaseAfterCooldown(300 * time.Millisecond)
		cancel() // the request ends; the hold must not
		if _, err := l.Lock(ctx, scope); !errors.Is(err, domain.ErrKeywordTargetingWriteInProgress) {
			t.Fatalf("Lock during the cooldown: %v, want ErrKeywordTargetingWriteInProgress", err)
		}
		waitForKeywordTargetingLockState(ctx, t, pool, scope, 0)
		next, err := l.Lock(ctx, scope)
		if err != nil {
			t.Fatalf("Lock after the cooldown: %v", err)
		}
		next.Release()
	})

	t.Run("an explicit Release ends the cooldown early", func(t *testing.T) {
		scope := "reddit/kwt-early-" + suffix + "/ad_groups/t5_b"
		hold, err := l.Lock(ctx, scope)
		if err != nil {
			t.Fatalf("Lock: %v", err)
		}
		hold.ReleaseAfterCooldown(time.Hour)
		hold.Release()
		waitForKeywordTargetingLockState(ctx, t, pool, scope, 0)
	})

	t.Run("shutdown releases a cooling hold", func(t *testing.T) {
		scope := "reddit/kwt-shutdown-" + suffix + "/ad_groups/t5_c"
		hold, err := l.Lock(ctx, scope)
		if err != nil {
			t.Fatalf("Lock: %v", err)
		}
		hold.ReleaseAfterCooldown(time.Hour)
		if n := keywordTargetingLockHolders(ctx, t, pool, scope); n != 1 {
			t.Fatalf("%d holders while cooling, want 1", n)
		}
		start := time.Now()
		StopCooldownsForShutdown(2 * time.Second)
		if took := time.Since(start); took > 2*time.Second {
			t.Errorf("shutdown waited %s for the cooling hold", took)
		}
		waitForKeywordTargetingLockState(ctx, t, pool, scope, 0)

		// After shutdown began, a new cooling hold releases at once rather than parking.
		late := "reddit/kwt-late-" + suffix + "/ad_groups/t5_d"
		h2, err := l.Lock(ctx, late)
		if err != nil {
			t.Fatalf("Lock after shutdown: %v", err)
		}
		h2.ReleaseAfterCooldown(time.Hour)
		waitForKeywordTargetingLockState(ctx, t, pool, late, 0)
	})
}

// keywordTargetingLockHolderPIDs returns the backend pids holding scope's lock.
func keywordTargetingLockHolderPIDs(ctx context.Context, t *testing.T, pool *pgxpool.Pool, scope string) []int32 {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT pid FROM pg_locks
		WHERE locktype = 'advisory' AND objsubid = 2 AND granted
		  AND classid::bigint = ($1::int4::bigint & 4294967295)
		  AND objid::bigint = ($2::int4::bigint & 4294967295)`, keywordTargetingLockClass, keywordTargetingLockKey(scope))
	if err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	pids, err := pgx.CollectRows(rows, pgx.RowTo[int32])
	if err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	return pids
}

// #910: LockAll takes every scope of the set on ONE session — one pooled connection checked out,
// one backend holding every key — and one Release frees them all and returns the connection. A
// set one of whose scopes is held elsewhere is refused at the bound with the retryable
// ErrKeywordTargetingWriteInProgress, holding none of the others and no connection afterwards.
func TestLiveKeywordTargetingWriteLock_LockAllOneSession(t *testing.T) {
	ctx := context.Background()
	pool := liveTestPool(t)
	l := NewKeywordTargetingWriteLockWithWait(&Pool{Pool: pool}, 150*time.Millisecond, 20*time.Millisecond)
	suffix := time.Now().Format("150405.000000000")
	a := "reddit/kwt-set-" + suffix + "/ad_groups/t5_a"
	b := "reddit/kwt-set-" + suffix + "/ad_groups/t5_b"
	c := "reddit/kwt-set-" + suffix + "/ad_groups/t5_c"

	hold, err := l.LockAll(ctx, []string{c, a, b})
	if err != nil {
		t.Fatalf("LockAll: %v", err)
	}
	// Registered after liveTestPool's Close, so it runs first: a fatal below cannot leave this
	// connection checked out and hang the pool's Close. Release is idempotent.
	t.Cleanup(hold.Release)
	if n := pool.Stat().AcquiredConns(); n != 1 {
		t.Errorf("%d connections checked out for a 3-scope set, want 1", n)
	}
	pa, pb, pc := keywordTargetingLockHolderPIDs(ctx, t, pool, a), keywordTargetingLockHolderPIDs(ctx, t, pool, b), keywordTargetingLockHolderPIDs(ctx, t, pool, c)
	if len(pa) != 1 || len(pb) != 1 || len(pc) != 1 || pa[0] != pb[0] || pb[0] != pc[0] {
		t.Fatalf("holder pids a=%v b=%v c=%v; want one session holding all three", pa, pb, pc)
	}
	if h, err := l.Lock(ctx, b); !errors.Is(err, domain.ErrKeywordTargetingWriteInProgress) {
		if h != nil {
			t.Cleanup(h.Release)
		}
		t.Fatalf("Lock(b) while the set holds it: %v, want ErrKeywordTargetingWriteInProgress", err)
	}
	hold.Release()
	for _, s := range []string{a, b, c} {
		waitForKeywordTargetingLockState(ctx, t, pool, s, 0)
	}

	// Hold elsewhere the scope whose key sorts LAST, so the set must take the other two before it
	// meets the held one and has to give them back: holding any other scope could let the attempt
	// stop before taking anything, and the give-back would go untested.
	byKey := []string{a, b, c}
	sort.Slice(byKey, func(i, j int) bool { return keywordTargetingLockKey(byKey[i]) < keywordTargetingLockKey(byKey[j]) })
	held, taken := byKey[2], byKey[:2]
	other, err := l.Lock(ctx, held)
	if err != nil {
		t.Fatalf("Lock(%s): %v", held, err)
	}
	t.Cleanup(other.Release)
	if h, err := l.LockAll(ctx, []string{a, b, c}); !errors.Is(err, domain.ErrKeywordTargetingWriteInProgress) {
		if h != nil {
			t.Cleanup(h.Release)
		}
		t.Fatalf("LockAll with %s held elsewhere: %v, want ErrKeywordTargetingWriteInProgress", held, err)
	}
	for _, s := range taken {
		if n := keywordTargetingLockHolders(ctx, t, pool, s); n != 0 {
			t.Errorf("%s has %d holders after the refused set; the set kept part of itself", s, n)
		}
	}
	if n := pool.Stat().AcquiredConns(); n != 1 {
		t.Errorf("%d connections checked out after the refused set, want 1 (the other holder only)", n)
	}
	other.Release()
	waitForKeywordTargetingLockState(ctx, t, pool, held, 0)
}
