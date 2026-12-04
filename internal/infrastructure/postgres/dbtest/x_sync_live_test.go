// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dbtest_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/indexer"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres/dbtest"
)

// xSyncRequest is the part of an indexer request these tests read.
type xSyncRequest struct {
	Action string `json:"action"`
	Sync   bool   `json:"sync"`
}

func decodeRequests(t *testing.T, payloads [][]byte) []xSyncRequest {
	t.Helper()
	out := make([]xSyncRequest, len(payloads))
	for i, p := range payloads {
		if err := json.Unmarshal(p, &out[i]); err != nil {
			t.Fatalf("decode request %d: %v", i, err)
		}
	}
	return out
}

func syncRelay(t *testing.T, pool *pgxpool.Pool, url string, wait time.Duration) *indexer.Relay {
	t.Helper()
	return indexer.NewRelay(postgres.NewOutboxRepo(&postgres.Pool{Pool: pool}), requestReplyPublisher(t, url), "Bearer service-token").
		WithSyncWait(wait)
}

func rowPublished(ctx context.Context, t *testing.T, pool *pgxpool.Pool, id int64) bool {
	t.Helper()
	var published bool
	if err := pool.QueryRow(ctx, `SELECT published_at IS NOT NULL FROM index_outbox WHERE id = $1`, id).Scan(&published); err != nil {
		t.Fatalf("read row %d: %v", id, err)
	}
	return published
}

// replaceWithXSync runs a brief update as an X-Sync request does: the repo write on a context
// carrying a wait set, then the wait over the rows it queued.
func replaceWithXSync(ctx context.Context, t *testing.T, pool *pgxpool.Pool, b *model.CampaignBrief) []int64 {
	t.Helper()
	waitCtx, wait := domain.WithIndexWait(ctx)
	next := *b
	if _, err := newBriefRepo(pool).ReplaceBrief(waitCtx, &next, b.Version, briefIndexPayload); err != nil {
		t.Fatalf("replace brief: %v", err)
	}
	return wait.IDs()
}

// An X-Sync update's row is published, with sync, before the wait returns.
func TestLiveXSyncUpdateIsPublishedBeforeTheWaitReturns(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	url, stub := startIndexerStub(t, func([]byte) string { return "OK" })
	relay := syncRelay(t, pool, url, 5*time.Second)

	created, err := newBriefRepo(pool).CreateBrief(ctx, draftBrief(dbtest.UniqueID(t, "proj"), dbtest.UniqueID(t, "slug")), nil)
	if err != nil {
		t.Fatalf("create brief: %v", err)
	}
	ids := replaceWithXSync(ctx, t, pool, created)
	if len(ids) != 1 {
		t.Fatalf("the update queued %v, want one row", ids)
	}

	res := relay.WaitForIndex(ctx, ids)

	if res.Outcome != domain.IndexWaitPublished {
		t.Fatalf("outcome = %v (%s), want published", res.Outcome, res.Reason)
	}
	if !rowPublished(ctx, t, pool, ids[0]) {
		t.Fatal("the row must be published when the wait returns")
	}
	_, payloads, legacy := stub.snapshot(t)
	reqs := decodeRequests(t, payloads)
	if len(reqs) != 1 || !reqs[0].Sync || reqs[0].Action != indexer.ActionUpdated || legacy != 0 {
		t.Fatalf("requests = %+v (legacy %d), want one update with sync", reqs, legacy)
	}
}

// An X-Sync write behind an older row held by another pod waits for that pod to deliver it:
// the indexer sees the older row first, and the wait still answers published.
func TestLiveXSyncWaitsForAPeersOlderRow(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	url, stub := startIndexerStub(t, func([]byte) string { return "OK" })
	podA := syncRelay(t, pool, url, 8*time.Second)

	created, err := newBriefRepo(pool).CreateBrief(ctx, draftBrief(dbtest.UniqueID(t, "proj"), dbtest.UniqueID(t, "slug")), nil)
	if err != nil {
		t.Fatalf("create brief: %v", err)
	}
	older := insertOutboxRow(ctx, t, pool, created.ID, indexer.ActionCreated)
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET leased_by = 'pod-b', leased_until = clock_timestamp() + interval '1 hour' WHERE id = $1`, older); err != nil {
		t.Fatalf("lease to pod B: %v", err)
	}
	ids := replaceWithXSync(ctx, t, pool, created)

	done := make(chan domain.IndexWaitResult, 1)
	go func() { done <- podA.WaitForIndex(ctx, ids) }()

	time.Sleep(600 * time.Millisecond)
	if subjects, _, _ := stub.snapshot(t); len(subjects) != 0 {
		t.Fatalf("pod A sent %d requests while an older row was held by pod B", len(subjects))
	}
	// Pod B's lease ends and its relay delivers the older row.
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET leased_by = NULL, leased_until = NULL WHERE id = $1`, older); err != nil {
		t.Fatalf("release pod B's lease: %v", err)
	}
	podB := syncRelay(t, pool, url, time.Second)
	podB.Start()
	t.Cleanup(func() { podB.Stop(time.Second) })

	res := <-done
	if res.Outcome != domain.IndexWaitPublished {
		t.Fatalf("outcome = %v (%s), want published", res.Outcome, res.Reason)
	}
	_, payloads, _ := stub.snapshot(t)
	reqs := decodeRequests(t, payloads)
	if len(reqs) != 2 || reqs[0].Action != indexer.ActionCreated || reqs[1].Action != indexer.ActionUpdated {
		t.Fatalf("requests = %+v, want the older create, then the X-Sync update", reqs)
	}
	if !reqs[1].Sync {
		t.Error("the X-Sync update must carry sync, whichever pod sent it")
	}
}

// With an older row nobody delivers, the waiter sends nothing (it never sends a row it did not
// queue, nor its own ahead of one) and answers pending when the wait ends.
func TestLiveXSyncNeverOvertakesAnUndeliveredOlderRow(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	url, stub := startIndexerStub(t, func([]byte) string { return "OK" })
	relay := syncRelay(t, pool, url, time.Second)

	created, err := newBriefRepo(pool).CreateBrief(ctx, draftBrief(dbtest.UniqueID(t, "proj"), dbtest.UniqueID(t, "slug")), nil)
	if err != nil {
		t.Fatalf("create brief: %v", err)
	}
	older := insertOutboxRow(ctx, t, pool, created.ID, indexer.ActionCreated)
	ids := replaceWithXSync(ctx, t, pool, created)

	res := relay.WaitForIndex(ctx, ids)

	if res.Outcome != domain.IndexWaitPending {
		t.Fatalf("outcome = %v (%s), want pending", res.Outcome, res.Reason)
	}
	if subjects, _, _ := stub.snapshot(t); len(subjects) != 0 {
		t.Fatalf("the waiter sent %d requests; it must send nothing ahead of the older row", len(subjects))
	}
	if rowPublished(ctx, t, pool, older) || rowPublished(ctx, t, pool, ids[0]) {
		t.Fatal("nothing should be published")
	}
}
