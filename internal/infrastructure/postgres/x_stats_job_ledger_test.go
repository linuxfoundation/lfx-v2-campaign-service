// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package postgres

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// liveTestPool opens a pool on TEST_DATABASE_URL for this package's in-package live tests, or
// skips. The schema is migrated by the dbtest harness (internal/infrastructure/postgres/dbtest),
// which CI runs in the same job; a test here that needs a table migrates first (migrateLive).
func liveTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping live test")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// A ledger with no pool cannot be asked: every call fails (closed), none panics.
func TestXStatsJobLedger_NoPoolFailsClosed(t *testing.T) {
	ctx := context.Background()
	for name, l := range map[string]*XStatsJobLedger{"nil": nil, "no pool": NewXStatsJobLedger(nil), "nil inner": NewXStatsJobLedger(&Pool{})} {
		if res, err := l.Reserve(ctx, "18ce54d4x5t", 6, 12, time.Hour); !errors.Is(err, errNoXStatsJobLedgerPool) || res.Taken {
			t.Errorf("%s: Reserve = (%+v, %v), want refused with no pool", name, res, err)
		}
		if err := l.Settle(ctx, "18ce54d4x5t", []int64{1}, nil, 0, time.Hour); !errors.Is(err, errNoXStatsJobLedgerPool) {
			t.Errorf("%s: Settle = %v", name, err)
		}
		if _, err := l.Abandoned(ctx, "18ce54d4x5t", 10); !errors.Is(err, errNoXStatsJobLedgerPool) {
			t.Errorf("%s: Abandoned = %v", name, err)
		}
		if err := l.Finished(ctx, "18ce54d4x5t", []string{"1"}); !errors.Is(err, errNoXStatsJobLedgerPool) {
			t.Errorf("%s: Finished = %v", name, err)
		}
	}
}

// A ledger whose database cannot be reached fails every call — closed — with errors that do not
// carry the configured user, password or database: they reach a warning log.
func TestXStatsJobLedger_UnreachableFailsClosedWithoutTheDSN(t *testing.T) {
	const dsn = "postgres://xledgeruser7:xledgerpass7@127.0.0.1:1/xledgerdb7?sslmode=disable&connect_timeout=1" // secretlint-disable-line -- intentional fake DSN, asserting the ledger's errors withhold it
	p, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(p.Close)
	l := NewXStatsJobLedger(&Pool{Pool: p})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, reserveErr := l.Reserve(ctx, "18ce54d4x5t", 6, 12, time.Hour)
	if res.Taken {
		t.Fatal("an unreachable ledger granted a reservation")
	}
	_, abandonedErr := l.Abandoned(ctx, "18ce54d4x5t", 10)
	for name, err := range map[string]error{
		"Reserve":   reserveErr,
		"Settle":    l.Settle(ctx, "18ce54d4x5t", []int64{1}, nil, 0, time.Hour),
		"Abandoned": abandonedErr,
		"Finished":  l.Finished(ctx, "18ce54d4x5t", []string{"1"}),
	} {
		if err == nil {
			t.Fatalf("%s against an unreachable database succeeded", name)
		}
		for _, secret := range []string{"xledgeruser7", "xledgerpass7", "xledgerdb7"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s error carries %q: %v", name, secret, err)
			}
		}
	}
}

// Four "replicas" (four pools) race 32 one-job Reserves on one account against a budget of 12:
// exactly 12 are granted. The per-account advisory lock is what makes it exact: with the lock
// statement replaced by one that always "acquires", concurrent counts both see room and both
// insert (13-14 granted). Live only; the dbtest live tests race it at production sizing.
func TestXStatsJobLedger_LiveRaceIsExact(t *testing.T) {
	pool := liveTestPool(t)
	if _, err := pool.Exec(context.Background(), "SELECT 1 FROM x_stats_job_slots LIMIT 1"); err != nil {
		t.Skipf("x_stats_job_slots not migrated in this database (run the dbtest harness first): %v", err)
	}
	race := func(account string) int32 {
		var granted atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 4 {
			p, err := pgxpool.New(context.Background(), pool.Config().ConnString())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(p.Close)
			l := NewXStatsJobLedger(&Pool{Pool: p})
			for range 8 {
				wg.Go(func() {
					<-start
					res, err := l.Reserve(context.Background(), account, 1, 12, time.Hour)
					if err != nil {
						t.Errorf("Reserve: %v", err)
						return
					}
					if res.Taken {
						granted.Add(1)
					}
				})
			}
		}
		close(start)
		wg.Wait()
		return granted.Load()
	}
	acct := func(tag string) string {
		a := "xsjb-" + tag + "-" + time.Now().Format("150405.000000000")
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), "DELETE FROM x_stats_job_slots WHERE ad_account_id = $1", a)
		})
		return a
	}
	if got := race(acct("race")); got != 12 {
		t.Errorf("32 racing Reserves were granted %d slots, want exactly 12", got)
	}
}
