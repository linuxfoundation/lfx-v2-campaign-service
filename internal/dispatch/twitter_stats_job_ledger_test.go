// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/twitter"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// failingXStatsJobLedger is a ledger whose database is down: every call fails.
type failingXStatsJobLedger struct{ calls atomic.Int32 }

var errLedgerDown = errors.New("acquire a connection: dial tcp CANARY")

func (f *failingXStatsJobLedger) Reserve(context.Context, string, int, int, time.Duration) (domain.XStatsJobReservation, error) {
	f.calls.Add(1)
	return domain.XStatsJobReservation{}, errLedgerDown
}

func (f *failingXStatsJobLedger) Settle(context.Context, string, []int64, []string, int, time.Duration) error {
	f.calls.Add(1)
	return errLedgerDown
}

func (f *failingXStatsJobLedger) Abandoned(context.Context, string, int) ([]string, error) {
	f.calls.Add(1)
	return nil, errLedgerDown
}

func (f *failingXStatsJobLedger) Finished(context.Context, string, []string) error {
	f.calls.Add(1)
	return errLedgerDown
}

// The production default: a dispatcher whose ledger was never bound refuses the audience read
// with ErrXStatsJobLedgerUnavailable before contacting X (fail closed), while the account
// monitor — bounded by its persisted pending report, not by this ledger — still submits.
func TestTwitter_XStatsJobLedger_UnboundFailsClosed(t *testing.T) {
	saved := newTwitterStatsJobLedger
	newTwitterStatsJobLedger = func() domain.XStatsJobLedger { return nil } // what production builds
	t.Cleanup(func() { newTwitterStatsJobLedger = saved })

	t.Setenv(constants.EnvTwitterMetricsEnabled, "true")
	s := newTwitterAudienceServer(t, "UTC")
	d := NewTwitterDispatcher(fakeConnReader{conn: activeTwitterConn(goodTwitterCreds)}, identityEncryptor{}, s.opts(twitterAudienceNow)...)
	if d.XStatsJobLedgerBound() {
		t.Fatal("a new dispatcher reports a bound ledger")
	}
	_, err := d.ReadTwitterAudienceInsights(context.Background(), "proj", model.ProviderTwitterAds, model.MetricsWindowToday, twitterScope("c1"))
	if !errors.Is(err, domain.ErrXStatsJobLedgerUnavailable) {
		t.Fatalf("err = %v, want ErrXStatsJobLedgerUnavailable", err)
	}
	if reqs := s.requests(); len(reqs) != 0 {
		t.Errorf("an unbudgeted read reached X: %v", reqs)
	}

	opts, calls, _ := twitterMonitorServer(t, twitterMonitorRoutes)
	reader := &scopedConnReader{rows: map[string]*model.Connection{"cncf": activeTwitterConn(goodTwitterCreds)}}
	md := NewTwitterDispatcher(reader, identityEncryptor{}, opts...)
	if _, err := md.SubmitAccountReport(context.Background(), "cncf", model.ProviderTwitterAds, "acc1", 7); err != nil {
		t.Errorf("monitor submit on a pod with no ledger: %v", err)
	}
	if calls.Load() == 0 {
		t.Error("the monitor submission did not reach X")
	}
}

// A ledger that cannot be asked refuses the read before any request to X, with the fixed
// sentinel, keeping the cause wrapped for the log.
func TestTwitter_XStatsJobLedger_ErrorFailsClosed(t *testing.T) {
	t.Setenv(constants.EnvTwitterMetricsEnabled, "true")
	s := newTwitterAudienceServer(t, "UTC")
	d := NewTwitterDispatcher(fakeConnReader{conn: activeTwitterConn(goodTwitterCreds)}, identityEncryptor{}, s.opts(twitterAudienceNow)...)
	ledger := &failingXStatsJobLedger{}
	d.SetXStatsJobLedger(ledger)
	_, err := d.ReadTwitterAudienceInsights(context.Background(), "proj", model.ProviderTwitterAds, model.MetricsWindowToday, twitterScope("c1"))
	if !errors.Is(err, domain.ErrXStatsJobLedgerUnavailable) || !errors.Is(err, errLedgerDown) {
		t.Fatalf("err = %v, want ErrXStatsJobLedgerUnavailable wrapping the cause", err)
	}
	if ledger.calls.Load() == 0 {
		t.Error("the ledger was never asked")
	}
	if reqs := s.requests(); len(reqs) != 0 {
		t.Errorf("a read the ledger could not budget reached X: %v", reqs)
	}
}

// TWO PODS, ONE BUDGET — the reason the lease could go. Two dispatchers (two replicas) bound to
// one ledger: earlier failed reads left 9 jobs on the account, pod A's read (3 jobs) is in flight,
// and pod B's read (3 more) would make 15 of 12, so pod B is refused BEFORE contacting X. Once
// pod A's read finishes and hands its reservation back, the same read on pod B is served. With
// a ledger per pod (the process-local budget the lease existed to protect) pod B could not see
// pod A's jobs or the abandoned ones, and would create its own.
func TestTwitter_XStatsJobLedger_TwoPodsShareOneBudget(t *testing.T) {
	s, podA := newGatedTwitterAudience(t)
	podB := NewTwitterDispatcher(fakeConnReader{conn: activeTwitterConn(goodTwitterCreds)}, identityEncryptor{}, s.opts(twitterAudienceNow)...)
	podB.audienceNow = podA.audienceNow
	shared := newLocalXStatsJobLedger(time.Now)
	podA.SetXStatsJobLedger(shared)
	podB.SetXStatsJobLedger(shared)

	// Nine jobs an earlier read (on some third pod) left with no usable id: they only expire.
	seed, err := shared.Reserve(context.Background(), "acc1", 9, twitterAudienceOutstandingJobBudget, time.Hour)
	if err != nil || !seed.Taken {
		t.Fatalf("seed: (%+v, %v)", seed, err)
	}
	if err := shared.Settle(context.Background(), "acc1", seed.SlotIDs, nil, 9, time.Hour); err != nil {
		t.Fatal(err)
	}

	first := make(chan error, 1)
	go func() {
		_, err := podA.ReadTwitterAudienceInsights(context.Background(), "proj", model.ProviderTwitterAds, model.MetricsWindowToday, twitterScope("c1"))
		first <- err
	}()
	waitFor(t, s.entered, "pod A's account read")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = podB.ReadTwitterAudienceInsights(ctx, "proj", model.ProviderTwitterAds, model.MetricsWindowToday, twitterScope("c1"))
	if err == nil || !strings.Contains(err.Error(), "may still be running") {
		t.Fatalf("pod B: err = %v, want the shared budget's refusal", err)
	}
	select {
	case <-s.entered:
		t.Fatal("pod B reached X past the shared budget")
	default:
	}

	s.release()
	if err := <-first; err != nil {
		t.Fatalf("pod A: %v", err)
	}
	if _, err := podB.ReadTwitterAudienceInsights(context.Background(), "proj", model.ProviderTwitterAds, model.MetricsWindowToday, twitterScope("c1")); err != nil {
		t.Errorf("pod B after pod A finished: %v", err)
	}
	// Both reads handed their reservations back: only the nine seeded jobs remain.
	if res, _ := shared.Reserve(context.Background(), "acc1", 3, twitterAudienceOutstandingJobBudget, time.Hour); !res.Taken || res.Outstanding != 9 {
		t.Errorf("after both reads: %+v, want 9 outstanding and room for 3", res)
	}
}

// Jobs a failed read left running on ONE pod count on every pod, and any pod may reconcile them
// with X: pod A abandons twelve named jobs; pod B is refused while X lists them running, and
// admitted once X reports them finished — which also frees them for pod A.
func TestTwitterAudienceGuard_AbandonedJobsAreSharedAcrossPods(t *testing.T) {
	shared := newLocalXStatsJobLedger(guardNow)
	podA, podB := newTwitterAudienceGuard(), newTwitterAudienceGuard()
	podA.bindLedger(shared)
	podB.bindLedger(shared)
	var fetches atomic.Int32
	for _, prefix := range []string{"1", "2"} {
		if _, err := podA.read(context.Background(), "acc1", "a"+prefix, 6, guardNow, nil, abandonedFetch(prefix, 6, &fetches)); !errors.Is(err, twitter.ErrAudienceJobsUnfinished) {
			t.Fatalf("pod A read %s: %v", prefix, err)
		}
	}
	ok := func(context.Context) (*twitter.AudienceInsights, error) { fetches.Add(1); return guardResult(), nil }
	var asked []string
	running := func(still []string) twitterAudienceRunningFn {
		return func(_ context.Context, ids []string) ([]string, error) {
			asked = append([]string(nil), ids...)
			return still, nil
		}
	}
	before := fetches.Load()
	if _, err := podB.read(context.Background(), "acc1", "b", 1, guardNow, running([]string{}), ok); err != nil {
		t.Fatalf("pod B, X reports pod A's jobs finished: %v", err)
	}
	if len(asked) != 12 {
		t.Errorf("pod B asked X about %d of pod A's jobs, want all 12", len(asked))
	}
	if fetches.Load() != before+1 {
		t.Error("pod B did not run its read")
	}
	if ids, _ := shared.Abandoned(context.Background(), "acc1", 100); len(ids) != 0 {
		t.Errorf("pod A's finished jobs still recorded: %v", ids)
	}
}

// Before reconciliation: while X lists pod A's jobs running, pod B is refused and creates nothing.
func TestTwitterAudienceGuard_OtherPodsAbandonedJobsRefuse(t *testing.T) {
	shared := newLocalXStatsJobLedger(guardNow)
	podA, podB := newTwitterAudienceGuard(), newTwitterAudienceGuard()
	podA.bindLedger(shared)
	podB.bindLedger(shared)
	var fetches atomic.Int32
	_, _ = podA.read(context.Background(), "acc1", "a", 6, guardNow, nil, abandonedFetch("1", 6, &fetches))
	_, _ = podA.read(context.Background(), "acc1", "b", 6, guardNow, nil, abandonedFetch("2", 6, &fetches))
	all := []string{"10", "11", "12", "13", "14", "15", "20", "21", "22", "23", "24", "25"}
	before := fetches.Load()
	_, err := podB.read(context.Background(), "acc1", "c", 1, guardNow,
		func(context.Context, []string) ([]string, error) { return all, nil },
		func(context.Context) (*twitter.AudienceInsights, error) { fetches.Add(1); return guardResult(), nil })
	if err == nil || !strings.Contains(err.Error(), "may still be running") || fetches.Load() != before {
		t.Fatalf("pod B: err = %v, fetches %d → %d; want refused before fetching", err, before, fetches.Load())
	}
}

// Settle keeps exactly the jobs a failed read left running — by id and anonymous — and drops the
// rest of its reservation; a successful read keeps none.
func TestLocalXStatsJobLedger_SettleKeepsOnlyLeftJobs(t *testing.T) {
	ctx := context.Background()
	l := newLocalXStatsJobLedger(guardNow)
	res, _ := l.Reserve(ctx, "acc1", 6, 12, time.Hour)
	if err := l.Settle(ctx, "acc1", res.SlotIDs, []string{"7", "8"}, 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	if ids, _ := l.Abandoned(ctx, "acc1", 10); strings.Join(ids, ",") != "7,8" {
		t.Errorf("abandoned = %v, want 7,8", ids)
	}
	if res, _ := l.Reserve(ctx, "acc1", 9, 12, time.Hour); !res.Taken || res.Outstanding != 3 {
		t.Errorf("after settle: %+v, want 3 outstanding", res)
	}
	full, _ := l.Reserve(ctx, "acc1", 1, 12, time.Hour)
	if full.Taken || full.Outstanding != 12 {
		t.Errorf("a full account: %+v, want refused at 12", full)
	}
	if err := l.Finished(ctx, "acc1", []string{"7"}); err != nil {
		t.Fatal(err)
	}
	if ids, _ := l.Abandoned(ctx, "acc1", 10); strings.Join(ids, ",") != "8" {
		t.Errorf("after Finished: %v, want 8", ids)
	}
}
