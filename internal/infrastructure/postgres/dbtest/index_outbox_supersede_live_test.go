// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dbtest_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/indexer"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres/dbtest"
)

// The relay reaches the stale scan through this interface.
var _ indexer.StaleIndexScanner = (*postgres.OutboxRepo)(nil)

// markAttempted records one failed delivery on a row, as the settle of a failed attempt does,
// with the backoff already served.
func markAttempted(ctx context.Context, t *testing.T, pool *pgxpool.Pool, id int64) {
	t.Helper()
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET attempts = attempts + 1, last_error = 'no ack',
		last_attempt_at = clock_timestamp() - INTERVAL '2 hours' WHERE id = $1`, id); err != nil {
		t.Fatalf("mark row %d attempted: %v", id, err)
	}
}

type outboxRowView struct {
	published, failed, superseded, syncRequested bool
	supersededBy                                 *int64
}

func readOutboxRow(ctx context.Context, t *testing.T, pool *pgxpool.Pool, id int64) outboxRowView {
	t.Helper()
	var v outboxRowView
	if err := pool.QueryRow(ctx, `SELECT published_at IS NOT NULL, failed_at IS NOT NULL, superseded_at IS NOT NULL,
		sync_requested, superseded_by FROM index_outbox WHERE id = $1`, id).
		Scan(&v.published, &v.failed, &v.superseded, &v.syncRequested, &v.supersededBy); err != nil {
		t.Fatalf("read row %d: %v", id, err)
	}
	return v
}

func drainAll(ctx context.Context, t *testing.T, repo *postgres.OutboxRepo) []int64 {
	t.Helper()
	var delivered []int64
	for pass := 0; pass < 4; pass++ {
		if _, _, err := repo.DrainPendingIndexMessages(ctx, 0, time.Minute, func(_ context.Context, m *model.OutboxMessage) error {
			delivered = append(delivered, m.ID)
			return nil
		}); err != nil {
			t.Fatalf("drain: %v", err)
		}
	}
	return delivered
}

// settle logs every failure it records, once, with ack_timeout set from the error; a failure
// settled after the lease passed to a peer records nothing and logs nothing.
func TestLiveSettleLogsEachRecordedFailure(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	timedOut := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "brief"), indexer.ActionCreated)
	lost := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "brief"), indexer.ActionCreated)
	if _, _, err := repo.DrainPendingIndexMessages(ctx, 0, time.Minute, func(_ context.Context, m *model.OutboxMessage) error {
		if m.ID == lost {
			// A peer takes the row mid-publish: this pod's settle no longer owns it.
			if _, err := pool.Exec(ctx, `UPDATE index_outbox SET leased_by = 'peer' WHERE id = $1`, lost); err != nil {
				t.Fatalf("hand the lease to a peer: %v", err)
			}
		}
		return fmt.Errorf("indexer: not acknowledged: %w: %w", model.ErrIndexAckTimeout, context.DeadlineExceeded)
	}); err != nil {
		t.Fatalf("drain: %v", err)
	}

	out := buf.String()
	const msg = `msg="index message delivery failed; it stays pending and retries after a backoff"`
	if n := strings.Count(out, msg); n != 1 {
		t.Fatalf("delivery-failure lines = %d, want 1 (the lost-lease settle must not log):\n%s", n, out)
	}
	if want := fmt.Sprintf("message_id=%d", timedOut); !strings.Contains(out, want) || !strings.Contains(out, "ack_timeout=true") || !strings.Contains(out, "attempts=1") {
		t.Fatalf("the failure line does not name row %d as an ack timeout on its first attempt:\n%s", timedOut, out)
	}
}

// Supersession applies only to a STUCK resource. A head that has never been tried is delivered
// in order with every row behind it, so the normal path keeps sending each action.
func TestLiveAnUntriedHeadIsNotSuperseded(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})

	obj := dbtest.UniqueID(t, "brief")
	created := insertOutboxRow(ctx, t, pool, obj, indexer.ActionCreated)
	updated := insertOutboxRow(ctx, t, pool, obj, indexer.ActionUpdated)
	deleted := insertOutboxRow(ctx, t, pool, obj, indexer.ActionDeleted)

	delivered := drainAll(ctx, t, repo)
	if len(delivered) != 3 || delivered[0] != created || delivered[1] != updated || delivered[2] != deleted {
		t.Fatalf("delivered %v, want every row in order [%d %d %d]", delivered, created, updated, deleted)
	}
	for _, id := range []int64{created, updated, deleted} {
		if v := readOutboxRow(ctx, t, pool, id); !v.published || v.superseded {
			t.Fatalf("row %d: published=%v superseded=%v, want published only", id, v.published, v.superseded)
		}
	}
}

// Every pending row older than the newest goes, middle rows included, and only the newest is
// sent. A failed row is never touched, and an X-Sync request's sync_requested moves to the row
// that replaced its row.
func TestLiveSupersessionKeepsOnlyTheNewestRow(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})

	obj := dbtest.UniqueID(t, "brief")
	failed := insertOutboxRow(ctx, t, pool, obj, indexer.ActionCreated)
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET failed_at = clock_timestamp() WHERE id = $1`, failed); err != nil {
		t.Fatalf("fail a row: %v", err)
	}
	head := insertOutboxRow(ctx, t, pool, obj, indexer.ActionUpdated)
	markAttempted(ctx, t, pool, head)
	middle := insertOutboxRow(ctx, t, pool, obj, indexer.ActionUpdated)
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET sync_requested = true WHERE id = $1`, middle); err != nil {
		t.Fatalf("mark the middle row sync_requested: %v", err)
	}
	newest := insertOutboxRow(ctx, t, pool, obj, indexer.ActionDeleted)

	var syncSeen bool
	if _, _, err := repo.DrainPendingIndexMessages(ctx, 0, time.Minute, func(_ context.Context, m *model.OutboxMessage) error {
		if m.ID != newest {
			t.Errorf("delivered row %d, want only the newest (%d)", m.ID, newest)
		}
		syncSeen = m.SyncRequested
		return nil
	}); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if !syncSeen {
		t.Error("the newest row was delivered without the sync_requested of the row it replaced")
	}
	for _, id := range []int64{head, middle} {
		v := readOutboxRow(ctx, t, pool, id)
		if !v.superseded || v.supersededBy == nil || *v.supersededBy != newest || v.published || v.failed {
			t.Errorf("row %d = %+v, want superseded by %d and neither published nor failed", id, v, newest)
		}
	}
	if v := readOutboxRow(ctx, t, pool, failed); !v.failed || v.superseded {
		t.Errorf("failed row = %+v, want it left failed and not superseded", v)
	}
	if v := readOutboxRow(ctx, t, pool, newest); !v.published {
		t.Errorf("newest row = %+v, want published", v)
	}
}

// A head under a live lease is in flight (or abandoned, with a lease that outlasts the
// indexer's own timeout): it is not superseded, and it keeps blocking the newer row.
func TestLiveALeasedHeadIsNotSuperseded(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})

	obj := dbtest.UniqueID(t, "brief")
	head := insertOutboxRow(ctx, t, pool, obj, indexer.ActionCreated)
	markAttempted(ctx, t, pool, head)
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET leased_by = 'peer', leased_until = clock_timestamp() + INTERVAL '1 hour' WHERE id = $1`, head); err != nil {
		t.Fatalf("lease the head to a peer: %v", err)
	}
	behind := insertOutboxRow(ctx, t, pool, obj, indexer.ActionDeleted)

	if delivered := drainAll(ctx, t, repo); len(delivered) != 0 {
		t.Fatalf("delivered %v while the head is leased, want nothing", delivered)
	}
	if v := readOutboxRow(ctx, t, pool, head); v.superseded {
		t.Fatalf("leased head = %+v, want it not superseded", v)
	}

	// Once the lease is gone the head is superseded on the next pass.
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET leased_until = clock_timestamp() - INTERVAL '1 second' WHERE id = $1`, head); err != nil {
		t.Fatalf("expire the lease: %v", err)
	}
	if delivered := drainAll(ctx, t, repo); len(delivered) != 1 || delivered[0] != behind {
		t.Fatalf("delivered %v after the lease expired, want only %d", delivered, behind)
	}
}

// Only the relay's claim supersedes. An X-Sync wait claims on every 200ms poll, so it leaves the
// stuck head for the relay's next pass and claims nothing behind it.
func TestLiveAnXSyncClaimDoesNotSupersede(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})

	obj := dbtest.UniqueID(t, "brief")
	head := insertOutboxRow(ctx, t, pool, obj, indexer.ActionCreated)
	markAttempted(ctx, t, pool, head)
	newest := insertOutboxRow(ctx, t, pool, obj, indexer.ActionUpdated)

	n, err := repo.DeliverIndexMessagesByID(ctx, []int64{newest}, time.Minute, func(context.Context, *model.OutboxMessage) error { return nil })
	if err != nil || n != 0 {
		t.Fatalf("X-Sync claim = (%d, %v), want nothing claimed behind the stuck head", n, err)
	}
	if v := readOutboxRow(ctx, t, pool, head); v.superseded {
		t.Fatalf("an X-Sync claim superseded the head: %+v", v)
	}
	if delivered := drainAll(ctx, t, repo); len(delivered) != 1 || delivered[0] != newest {
		t.Fatalf("relay delivered %v, want only %d", delivered, newest)
	}
}

// The legacy-subject publish spacing is enforced in the shared claim, so it holds across
// replicas: once one pod has published a resource's row, another pod does not claim the next row
// for that resource until the spacing has passed (#776 review). Other resources are unaffected,
// and an unspaced claim (request/reply) is not held back.
func TestLivePublishSpacingHoldsAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	podA := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})
	podB := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})
	const spacing = 30 * time.Second

	obj := dbtest.UniqueID(t, "campaign")
	created := insertOutboxRow(ctx, t, pool, obj, indexer.ActionCreated)
	deleted := insertOutboxRow(ctx, t, pool, obj, indexer.ActionDeleted)
	other := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "other"), indexer.ActionCreated)

	drain := func(repo *postgres.OutboxRepo, spacing time.Duration) []int64 {
		t.Helper()
		var got []int64
		if _, _, err := repo.DrainPendingIndexMessagesSpaced(ctx, 0, time.Minute, spacing, func(_ context.Context, m *model.OutboxMessage) error {
			got = append(got, m.ID)
			return nil
		}); err != nil {
			t.Fatalf("drain: %v", err)
		}
		return got
	}

	if got := drain(podA, spacing); len(got) != 2 || got[0] != created || got[1] != other {
		t.Fatalf("pod A delivered %v, want the create (%d) and the other resource's row (%d)", got, created, other)
	}
	if got := drain(podB, spacing); len(got) != 0 {
		t.Fatalf("pod B delivered %v right after pod A published the create, want nothing until the spacing passes", got)
	}
	if got := drain(podB, 0); len(got) != 1 || got[0] != deleted {
		t.Fatalf("an unspaced claim delivered %v, want the delete (%d)", got, deleted)
	}
	// Put the delete back for the spaced check below.
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET published_at = NULL WHERE id = $1`, deleted); err != nil {
		t.Fatalf("put the delete back: %v", err)
	}

	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET published_at = clock_timestamp() - INTERVAL '31 seconds' WHERE id = $1`, created); err != nil {
		t.Fatalf("age the create's publish: %v", err)
	}
	if got := drain(podB, spacing); len(got) != 1 || got[0] != deleted {
		t.Fatalf("pod B delivered %v once the spacing passed, want the delete (%d)", got, deleted)
	}
}

// An X-Sync request waiting on a superseded row is answered by the row that replaced it.
func TestLiveASupersededRowReportsTheStateOfItsReplacement(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})

	obj := dbtest.UniqueID(t, "brief")
	head := insertOutboxRow(ctx, t, pool, obj, indexer.ActionCreated)
	markAttempted(ctx, t, pool, head)
	newest := insertOutboxRow(ctx, t, pool, obj, indexer.ActionUpdated)
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET superseded_at = clock_timestamp(), superseded_by = $2 WHERE id = $1`, head, newest); err != nil {
		t.Fatalf("supersede the head: %v", err)
	}

	assertState := func(want model.OutboxRowState) {
		t.Helper()
		states, err := repo.IndexMessageStates(ctx, []int64{head})
		if err != nil {
			t.Fatalf("states: %v", err)
		}
		if states[head] != want {
			t.Fatalf("superseded row state = %v, want %v", states[head], want)
		}
	}
	assertState(model.OutboxRowPending)

	// Two successive supersessions, A -> B -> D, with A's own link left pointing at B. A row C of
	// the same resource between B and D (one that committed late, after B was superseded) failed,
	// but it is not on the chain and must not answer for A: the lookup follows the links to D.
	between := insertOutboxRow(ctx, t, pool, obj, indexer.ActionUpdated)
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET failed_at = clock_timestamp() WHERE id = $1`, between); err != nil {
		t.Fatalf("fail the row between: %v", err)
	}
	replacement := insertOutboxRow(ctx, t, pool, obj, indexer.ActionUpdated)
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET superseded_at = clock_timestamp(), superseded_by = $2 WHERE id = $1`,
		newest, replacement); err != nil {
		t.Fatalf("supersede B onto D: %v", err)
	}
	assertState(model.OutboxRowPending)
	newest = replacement

	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET failed_at = clock_timestamp() WHERE id = $1`, newest); err != nil {
		t.Fatalf("fail the replacement: %v", err)
	}
	assertState(model.OutboxRowFailed)

	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET failed_at = NULL, published_at = clock_timestamp() WHERE id = $1`, newest); err != nil {
		t.Fatalf("publish the replacement: %v", err)
	}
	assertState(model.OutboxRowPublished)

	// The replacement is pruned only after it was published.
	if _, err := pool.Exec(ctx, `DELETE FROM index_outbox WHERE id = $1`, newest); err != nil {
		t.Fatalf("prune the replacement: %v", err)
	}
	assertState(model.OutboxRowPublished)
}

// The stale scan reports pending rows past the threshold, oldest first, and nothing that is
// settled (published, failed or superseded) or still young.
func TestLiveStalePendingIndexMessages(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})

	age := func(id int64) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE index_outbox SET created_at = now() - INTERVAL '1 hour' WHERE id = $1`, id); err != nil {
			t.Fatalf("age row %d: %v", id, err)
		}
	}
	stale := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "stale"), indexer.ActionCreated)
	age(stale)
	markAttempted(ctx, t, pool, stale)
	_ = insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "young"), indexer.ActionCreated)
	for _, settle := range []string{
		`UPDATE index_outbox SET published_at = clock_timestamp() WHERE id = $1`,
		`UPDATE index_outbox SET failed_at = clock_timestamp() WHERE id = $1`,
		`UPDATE index_outbox SET superseded_at = clock_timestamp() WHERE id = $1`,
	} {
		id := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "settled"), indexer.ActionCreated)
		age(id)
		if _, err := pool.Exec(ctx, settle, id); err != nil {
			t.Fatalf("settle row %d: %v", id, err)
		}
	}

	got, err := repo.StalePendingIndexMessages(ctx, 10*time.Minute, 0)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(got) != 1 || got[0].ID != stale || got[0].Attempts != 1 || got[0].LastError != "no ack" || got[0].LastAttemptAt == nil {
		t.Fatalf("stale rows = %+v, want only row %d with its attempt recorded", got, stale)
	}
}

// Superseded rows are delivered history: the prune removes them after the retention window and
// never a pending row.
func TestLivePruneRemovesOldSupersededRows(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})

	old := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "old"), indexer.ActionCreated)
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET superseded_at = now() - INTERVAL '30 days' WHERE id = $1`, old); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	recent := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "recent"), indexer.ActionCreated)
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET superseded_at = now() WHERE id = $1`, recent); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	pending := insertOutboxRow(ctx, t, pool, dbtest.UniqueID(t, "pending"), indexer.ActionCreated)
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET created_at = now() - INTERVAL '30 days' WHERE id = $1`, pending); err != nil {
		t.Fatalf("age: %v", err)
	}

	n, err := repo.PrunePublishedIndexMessages(ctx, 0, 0)
	if err != nil || n != 1 {
		t.Fatalf("prune = (%d, %v), want 1 row", n, err)
	}
	rows, err := pool.Query(ctx, `SELECT id FROM index_outbox ORDER BY id`)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	left, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(left) != 2 || left[0] != recent || left[1] != pending {
		t.Fatalf("rows left = %v, want [%d %d]", left, recent, pending)
	}
}

// A binary that predates 000065 treats every row with published_at NULL as pending, so the down
// migration retires superseded rows first, as 000061's does for failed rows.
func TestLiveMigration000065DownRetiresSupersededRows(t *testing.T) {
	_ = dbtest.Pool(t)
	ctx := context.Background()

	dsn := freshDatabase(ctx, t)
	m := newMigrator(t, dsn)
	if err := m.Migrate(65); err != nil {
		t.Fatalf("migrate to 65: %s", dbtest.SafeDSNErrFor(dsn, err))
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to the scratch database: %s", dbtest.SafeDSNErrFor(dsn, err))
	}
	defer func() { _ = conn.Close(ctx) }()

	var superseded, pending int64
	if err := conn.QueryRow(ctx, `INSERT INTO index_outbox (object_type, object_id, payload, superseded_at)
		VALUES ('brief', 'b1', '{}', clock_timestamp()) RETURNING id`).Scan(&superseded); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := conn.QueryRow(ctx, `INSERT INTO index_outbox (object_type, object_id, payload)
		VALUES ('brief', 'b1', '{}') RETURNING id`).Scan(&pending); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := m.Migrate(64); err != nil {
		t.Fatalf("migrate down to 64: %s", dbtest.SafeDSNErrFor(dsn, err))
	}
	rows, err := conn.Query(ctx, `SELECT id FROM index_outbox WHERE published_at IS NULL ORDER BY id`)
	if err != nil {
		t.Fatalf("read pending rows: %v", err)
	}
	stillPending, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatalf("read pending rows: %v", err)
	}
	if len(stillPending) != 1 || stillPending[0] != pending {
		t.Fatalf("pending rows after the down migration = %v, want only %d", stillPending, pending)
	}
}
