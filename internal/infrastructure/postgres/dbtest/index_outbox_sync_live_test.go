// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dbtest_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/indexer"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres/dbtest"
)

func briefIndexPayload(b *model.CampaignBrief) ([]byte, error) {
	return json.Marshal(indexer.NewTransaction(indexer.ActionUpdated, indexer.ObjectTypeBrief, b.ID, b.ProjectID, "",
		indexer.BriefDoc{ID: b.ID, ProjectID: b.ProjectID, Version: b.Version}, b.EventSlug))
}

// insertOutboxRow queues one row directly, as a write without X-Sync does.
func insertOutboxRow(ctx context.Context, t *testing.T, pool *pgxpool.Pool, objectID, action string) int64 {
	t.Helper()
	payload, err := json.Marshal(indexer.NewTransaction(action, indexer.ObjectTypeBrief, objectID, "cncf", "Bearer t", map[string]any{"id": objectID}))
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	var id int64
	if err := pool.QueryRow(ctx, `INSERT INTO index_outbox (object_type, object_id, payload) VALUES ($1, $2, $3) RETURNING id`,
		indexer.ObjectTypeBrief, objectID, payload).Scan(&id); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	return id
}

func syncRequested(ctx context.Context, t *testing.T, pool *pgxpool.Pool, id int64) bool {
	t.Helper()
	var v bool
	if err := pool.QueryRow(ctx, `SELECT sync_requested FROM index_outbox WHERE id = $1`, id).Scan(&v); err != nil {
		t.Fatalf("read sync_requested of %d: %v", id, err)
	}
	return v
}

// A row queued without X-Sync, including by a binary that predates the column, takes the
// default: it is never sent with sync.
func TestLiveSyncRequestedDefaultsToFalse(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	id := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "brief"), indexer.ActionUpdated)
	if syncRequested(ctx, t, pool, id) {
		t.Fatal("a row queued without X-Sync is marked sync_requested")
	}
}

// With an IndexWait on the context the repo write marks its row and records the id; without
// one, the row is queued exactly as before.
func TestLiveEnqueueRecordsTheRowOnlyForAnXSyncWrite(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	repo := newBriefRepo(pool)
	project := dbtest.UniqueID(t, "proj")

	plain, err := repo.CreateBrief(ctx, draftBrief(project, dbtest.UniqueID(t, "slug")), briefIndexPayload)
	if err != nil {
		t.Fatalf("create without X-Sync: %v", err)
	}
	var plainID int64
	if err := pool.QueryRow(ctx, `SELECT id FROM index_outbox WHERE object_id = $1`, plain.ID).Scan(&plainID); err != nil {
		t.Fatalf("read the plain row: %v", err)
	}
	if syncRequested(ctx, t, pool, plainID) {
		t.Fatal("a write without X-Sync marked its row sync_requested")
	}

	waitCtx, wait := domain.WithIndexWait(ctx)
	synced, err := repo.CreateBrief(waitCtx, draftBrief(project, dbtest.UniqueID(t, "slug")), briefIndexPayload)
	if err != nil {
		t.Fatalf("create with X-Sync: %v", err)
	}
	ids := wait.IDs()
	if len(ids) != 1 {
		t.Fatalf("recorded ids = %v, want the one row the create queued", ids)
	}
	var objectID string
	if err := pool.QueryRow(ctx, `SELECT object_id FROM index_outbox WHERE id = $1`, ids[0]).Scan(&objectID); err != nil {
		t.Fatalf("read the recorded row: %v", err)
	}
	if objectID != synced.ID || !syncRequested(ctx, t, pool, ids[0]) {
		t.Fatalf("recorded row is for %q (sync_requested=%v), want the new brief %q marked", objectID, syncRequested(ctx, t, pool, ids[0]), synced.ID)
	}
}

// The by-id claim follows the relay's rules: it takes only the given ids, never a row behind an
// older pending row for the same resource or under a peer's live lease, and a failed
// predecessor does not block.
func TestLiveDeliverByIDKeepsTheRelaysClaimRules(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})

	blocked := dbtest.UniqueID(t, "blocked")
	head := insertOutboxRow(ctx, t, pool, blocked, indexer.ActionCreated)
	behind := insertOutboxRow(ctx, t, pool, blocked, indexer.ActionUpdated)

	leasedObj := dbtest.UniqueID(t, "leased")
	leased := insertOutboxRow(ctx, t, pool, leasedObj, indexer.ActionUpdated)
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET leased_by = 'peer', leased_until = clock_timestamp() + interval '1 hour' WHERE id = $1`, leased); err != nil {
		t.Fatalf("lease to a peer: %v", err)
	}

	failedObj := dbtest.UniqueID(t, "failed")
	failedHead := insertOutboxRow(ctx, t, pool, failedObj, indexer.ActionCreated)
	afterFailed := insertOutboxRow(ctx, t, pool, failedObj, indexer.ActionUpdated)
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET failed_at = clock_timestamp() WHERE id = $1`, failedHead); err != nil {
		t.Fatalf("fail the head: %v", err)
	}
	other := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "other"), indexer.ActionUpdated)

	var delivered []int64
	n, err := repo.DeliverIndexMessagesByID(ctx, []int64{behind, leased, afterFailed}, time.Minute,
		func(_ context.Context, m *model.OutboxMessage) error {
			delivered = append(delivered, m.ID)
			return nil
		})
	if err != nil || n != 1 {
		t.Fatalf("deliver by id = (%d, %v), want one row claimed", n, err)
	}
	if len(delivered) != 1 || delivered[0] != afterFailed {
		t.Fatalf("delivered %v, want only %d (behind a failed head)", delivered, afterFailed)
	}

	states, err := repo.IndexMessageStates(ctx, []int64{head, behind, leased, failedHead, afterFailed, other})
	if err != nil {
		t.Fatalf("states: %v", err)
	}
	want := map[int64]model.OutboxRowState{
		head: model.OutboxRowPending, behind: model.OutboxRowPending, leased: model.OutboxRowPending,
		failedHead: model.OutboxRowFailed, afterFailed: model.OutboxRowPublished, other: model.OutboxRowPending,
	}
	for id, s := range want {
		if states[id] != s {
			t.Errorf("row %d state = %v, want %v", id, states[id], s)
		}
	}
}

// The by-id claim hands sync_requested to the deliverer and settles through the relay's settle:
// a rejection moves the row to failed, a transient failure releases the lease with backoff, and
// an abandoned request keeps the lease.
func TestLiveDeliverByIDSettlesLikeTheRelay(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})

	rejected := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "rej"), indexer.ActionUpdated)
	transient := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "tra"), indexer.ActionUpdated)
	abandoned := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "aba"), indexer.ActionUpdated)
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET sync_requested = true WHERE id = ANY($1)`, []int64{rejected, transient, abandoned}); err != nil {
		t.Fatalf("mark sync_requested: %v", err)
	}

	errs := map[int64]error{
		rejected:  model.ErrIndexMessageRejected,
		transient: errors.New("indexer: not acknowledged: ERROR: transient: opensearch"),
		abandoned: model.ErrIndexDeliveryAbandoned,
	}
	const lease = 300 * time.Second
	n, err := repo.DeliverIndexMessagesByID(ctx, []int64{rejected, transient, abandoned}, lease,
		func(_ context.Context, m *model.OutboxMessage) error {
			if !m.SyncRequested {
				t.Errorf("row %d delivered without SyncRequested", m.ID)
			}
			return errs[m.ID]
		})
	if err != nil || n != 3 {
		t.Fatalf("deliver by id = (%d, %v), want three rows claimed", n, err)
	}

	type row struct {
		failed   bool
		leased   bool
		leftSecs float64
		attempts int
		lastErr  string
	}
	read := func(id int64) row {
		var r row
		if err := pool.QueryRow(ctx, `SELECT failed_at IS NOT NULL, leased_by IS NOT NULL,
			COALESCE(EXTRACT(EPOCH FROM leased_until - clock_timestamp()), 0)::float8, attempts, COALESCE(last_error, '')
			FROM index_outbox WHERE id = $1`, id).Scan(&r.failed, &r.leased, &r.leftSecs, &r.attempts, &r.lastErr); err != nil {
			t.Fatalf("read row %d: %v", id, err)
		}
		return r
	}
	if r := read(rejected); !r.failed || r.leased {
		t.Errorf("rejected row = %+v, want failed with the lease released", r)
	}
	if r := read(transient); r.failed || r.leased || r.attempts != 1 || !strings.Contains(r.lastErr, "transient") {
		t.Errorf("transient row = %+v, want pending, lease released, one attempt recorded", r)
	}
	if r := read(abandoned); r.failed || !r.leased || r.leftSecs < (lease-10*time.Second).Seconds() || r.attempts != 1 {
		t.Errorf("abandoned row = %+v, want pending with the %s lease kept", r, lease)
	}
}

// A row the deliverer gives up unsent, and a row still claimed when the request ends, are both
// released with no attempt counted: nothing reached the indexer, so neither the row nor its
// resource's later rows may wait out the lease or a backoff.
func TestLiveDeliverByIDReleasesRowsItDidNotSend(t *testing.T) {
	pool := scratchOutboxPool(context.Background(), t)
	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	givenUp := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "given-up"), indexer.ActionUpdated)
	unreached := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "unreached"), indexer.ActionUpdated)

	var delivered []int64
	n, err := repo.DeliverIndexMessagesByID(ctx, []int64{givenUp, unreached}, 300*time.Second,
		func(_ context.Context, m *model.OutboxMessage) error {
			delivered = append(delivered, m.ID)
			cancel()
			return model.ErrIndexDeliveryNotSent
		})
	if err != nil || n != 2 {
		t.Fatalf("deliver by id = (%d, %v), want two rows claimed", n, err)
	}
	if len(delivered) != 1 || delivered[0] != givenUp {
		t.Fatalf("delivered %v, want only %d before the request ended", delivered, givenUp)
	}

	for _, id := range []int64{givenUp, unreached} {
		var leased, attempted bool
		var attempts int
		if err := pool.QueryRow(context.Background(), `SELECT leased_by IS NOT NULL, last_attempt_at IS NOT NULL, attempts
			FROM index_outbox WHERE id = $1`, id).Scan(&leased, &attempted, &attempts); err != nil {
			t.Fatalf("read row %d: %v", id, err)
		}
		if leased || attempted || attempts != 0 {
			t.Errorf("row %d: leased=%v attempted=%v attempts=%d, want released with no attempt", id, leased, attempted, attempts)
		}
	}
}

// An id with no row (its transaction rolled back) is absent from the states, and an empty list
// asks nothing.
func TestLiveIndexMessageStatesOmitsMissingRows(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})

	id := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "gone"), indexer.ActionUpdated)
	if _, err := pool.Exec(ctx, `DELETE FROM index_outbox WHERE id = $1`, id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	states, err := repo.IndexMessageStates(ctx, []int64{id})
	if err != nil {
		t.Fatalf("states: %v", err)
	}
	if _, ok := states[id]; ok {
		t.Fatalf("states = %v, want the missing row absent", states)
	}
	if empty, err := repo.IndexMessageStates(ctx, nil); err != nil || len(empty) != 0 {
		t.Fatalf("states(nil) = (%v, %v), want empty", empty, err)
	}
}
