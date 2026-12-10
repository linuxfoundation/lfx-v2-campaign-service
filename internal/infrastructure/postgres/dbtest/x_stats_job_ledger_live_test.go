// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dbtest_test

import (
	"context"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres/dbtest"
)

// The audience read's production sizing: a six-job read against the account's budget of 12.
const (
	xReadJobs   = 6
	xJobBudget  = 12
	xJobHold    = time.Hour
	xRacePerPod = 10
)

func xSlots(t *testing.T, pool *pgxpool.Pool, account string) (all, named int) {
	t.Helper()
	err := pool.QueryRow(context.Background(),
		`SELECT count(*), count(job_id) FROM x_stats_job_slots WHERE ad_account_id = $1 AND expires_at > clock_timestamp()`, account).Scan(&all, &named)
	if err != nil {
		t.Fatalf("count slots: %v", err)
	}
	return all, named
}

// TWO PROCESSES, ONE BUDGET. Three ledgers on three separate pools — three replicas, the
// production replicaCount — race ten six-job Reserves each on one ad account: exactly two are
// granted between them (12 of 12), not two each, and every refusal reports the full count. This is
// what lets any pod create X stats jobs where the lease let only one.
func TestLiveXStatsJobLedger_ReplicasCannotExceedTheBudget(t *testing.T) {
	ledgers := []*postgres.XStatsJobLedger{
		postgres.NewXStatsJobLedger(processPool(t)),
		postgres.NewXStatsJobLedger(processPool(t)),
		postgres.NewXStatsJobLedger(processPool(t)),
	}
	pool := dbtest.Pool(t)
	account := dbtest.UniqueID(t, "xacct")

	var (
		wg      sync.WaitGroup
		start   = make(chan struct{})
		granted atomic.Int32
		mu      sync.Mutex
		refused []int
	)
	for _, l := range ledgers {
		for range xRacePerPod {
			wg.Go(func() {
				<-start
				res, err := l.Reserve(context.Background(), account, xReadJobs, xJobBudget, xJobHold)
				if err != nil {
					t.Errorf("Reserve: %v", err)
					return
				}
				if res.Taken {
					if len(res.SlotIDs) != xReadJobs {
						t.Errorf("granted %d slot ids, want %d", len(res.SlotIDs), xReadJobs)
					}
					granted.Add(1)
					return
				}
				mu.Lock()
				refused = append(refused, res.Outstanding)
				mu.Unlock()
			})
		}
	}
	close(start)
	wg.Wait()
	if got := granted.Load(); got != xJobBudget/xReadJobs {
		t.Errorf("three replicas were granted %d six-job reads, want exactly %d", got, xJobBudget/xReadJobs)
	}
	if all, _ := xSlots(t, pool, account); all != xJobBudget {
		t.Errorf("%d slots recorded, want %d", all, xJobBudget)
	}
	for _, n := range refused {
		if n != xJobBudget {
			t.Errorf("a refusal reported %d outstanding, want %d", n, xJobBudget)
			break
		}
	}
	// Per account: another account's budget is untouched.
	if res, err := ledgers[0].Reserve(context.Background(), dbtest.UniqueID(t, "xother"), xReadJobs, xJobBudget, xJobHold); err != nil || !res.Taken {
		t.Errorf("a fresh account's Reserve = (%+v, %v), want granted", res, err)
	}
}

// A read's lifecycle across replicas: one pod reserves and settles a failure that left jobs
// running; ANOTHER pod sees them (Abandoned), and after X reports one finished it removes it
// (Finished) and its own reservation fits. A successful read settles to nothing.
func TestLiveXStatsJobLedger_SettleAbandonedFinishedAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	podA := postgres.NewXStatsJobLedger(processPool(t))
	podB := postgres.NewXStatsJobLedger(processPool(t))
	pool := dbtest.Pool(t)
	account := dbtest.UniqueID(t, "xacct")

	ok, err := podA.Reserve(ctx, account, xReadJobs, xJobBudget, xJobHold)
	if err != nil || !ok.Taken {
		t.Fatalf("pod A ok read: (%+v, %v)", ok, err)
	}
	failed, err := podA.Reserve(ctx, account, xReadJobs, xJobBudget, xJobHold)
	if err != nil || !failed.Taken {
		t.Fatalf("pod A failing read: (%+v, %v)", failed, err)
	}
	if full, err := podB.Reserve(ctx, account, 1, xJobBudget, xJobHold); err != nil || full.Taken || full.Outstanding != 12 {
		t.Fatalf("pod B while pod A holds 12 = (%+v, %v), want refused at 12", full, err)
	}
	// The successful read hands everything back; the failed one left 4 jobs by id and 1 unknown.
	if err := podA.Settle(ctx, account, ok.SlotIDs, nil, 0, xJobHold); err != nil {
		t.Fatalf("settle ok: %v", err)
	}
	if err := podA.Settle(ctx, account, failed.SlotIDs, []string{"901", "902", "903", "904"}, 1, xJobHold); err != nil {
		t.Fatalf("settle failed: %v", err)
	}
	if all, named := xSlots(t, pool, account); all != 5 || named != 4 {
		t.Fatalf("after settling: %d slots (%d named), want 5 (4 named)", all, named)
	}
	ids, err := podB.Abandoned(ctx, account, 200)
	sort.Strings(ids)
	if err != nil || strings.Join(ids, ",") != "901,902,903,904" {
		t.Fatalf("pod B sees abandoned %v (%v), want pod A's four named jobs", ids, err)
	}
	if err := podB.Finished(ctx, account, []string{"901", "902"}); err != nil {
		t.Fatalf("finished: %v", err)
	}
	if res, err := podB.Reserve(ctx, account, 9, xJobBudget, xJobHold); err != nil || !res.Taken || res.Outstanding != 3 {
		t.Fatalf("pod B after two finished = (%+v, %v), want granted over 3 outstanding", res, err)
	}
}

// Slots expire on the database's clock, and the next Reserve prunes them: a pod that died with a
// reservation held does not hold the account forever.
func TestLiveXStatsJobLedger_SlotsExpire(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.Pool(t)
	l := postgres.NewXStatsJobLedger(&postgres.Pool{Pool: pool})
	account := dbtest.UniqueID(t, "xacct")
	if res, err := l.Reserve(ctx, account, xJobBudget, xJobBudget, time.Second); err != nil || !res.Taken {
		t.Fatalf("Reserve = (%+v, %v)", res, err)
	}
	if res, err := l.Reserve(ctx, account, 1, xJobBudget, xJobHold); err != nil || res.Taken {
		t.Fatalf("Reserve on a full account = (%+v, %v), want refused", res, err)
	}
	time.Sleep(1200 * time.Millisecond)
	if res, err := l.Reserve(ctx, account, xReadJobs, xJobBudget, xJobHold); err != nil || !res.Taken || res.Outstanding != 0 {
		t.Fatalf("Reserve after the hold = (%+v, %v), want granted over 0 outstanding", res, err)
	}
	var stale int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM x_stats_job_slots WHERE ad_account_id = $1 AND expires_at <= clock_timestamp()`, account).Scan(&stale); err != nil {
		t.Fatal(err)
	}
	if stale != 0 {
		t.Errorf("%d expired slots left after a Reserve pruned", stale)
	}
}

// A Reserve that finds another holding the account's lock does not block on it: it retries
// briefly, and inside its own timeout it is granted once the holder commits.
func TestLiveXStatsJobLedger_HeldLockIsRetried(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.Pool(t)
	account := dbtest.UniqueID(t, "xacct")
	l := postgres.NewXStatsJobLedger(processPool(t))
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The timer and the deferred cleanup both release the holder; a pgx transaction is not safe
	// for concurrent use, so the rollback runs once and a second caller waits for it.
	var release sync.Once
	rollback := func() { release.Do(func() { _ = holder.Rollback(ctx) }) }
	defer rollback()
	class, key := postgres.XStatsJobLedgerLockKeys(account)
	if _, err := holder.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", class, key); err != nil {
		t.Fatalf("hold the lock: %v", err)
	}
	time.AfterFunc(200*time.Millisecond, rollback)
	start := time.Now()
	res, err := l.Reserve(ctx, account, xReadJobs, xJobBudget, xJobHold)
	if err != nil || !res.Taken {
		t.Fatalf("Reserve behind a held lock = (%+v, %v), want granted once it is released", res, err)
	}
	if waited := time.Since(start); waited < 150*time.Millisecond {
		t.Errorf("granted after %s while the lock was held for 200ms", waited)
	}
}

// Postgres unavailable: every call returns an error, never a grant — the dispatcher then refuses
// the read before contacting X (fail closed).
func TestLiveXStatsJobLedger_UnavailableDatabaseFailsClosed(t *testing.T) {
	p := processPool(t)
	p.Close()
	l := postgres.NewXStatsJobLedger(p)
	ctx := context.Background()
	if res, err := l.Reserve(ctx, dbtest.UniqueID(t, "xacct"), xReadJobs, xJobBudget, xJobHold); err == nil || res.Taken {
		t.Fatalf("Reserve on a closed pool = (%+v, %v), want an error and no slot", res, err)
	}
	if _, err := l.Abandoned(ctx, "acc", 10); err == nil {
		t.Error("Abandoned on a closed pool succeeded")
	}
	if err := l.Settle(ctx, "acc", []int64{1}, nil, 0, xJobHold); err == nil {
		t.Error("Settle on a closed pool succeeded")
	}
}
