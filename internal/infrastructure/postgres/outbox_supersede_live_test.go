// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package postgres

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// scratchOutboxRepo returns an OutboxRepo over a freshly migrated database of its own: the
// supersede pass and the relay's claim work on the whole table, so against the shared test
// database they would touch other tests' rows. In-package (not dbtest) because supersedeQuery
// and supersedeStuck are unexported; dbtest imports this package, so this file cannot import it.
func scratchOutboxRepo(ctx context.Context, t *testing.T) (*OutboxRepo, *Pool) {
	t.Helper()
	shared := reconcileTestPool(t)
	base, err := url.Parse(shared.Config().ConnString())
	if err != nil {
		t.Fatalf("parse the test database URL: %v", err)
	}
	name := "outbox_scratch_" + reconcileUniqueID(t, "db")[len("reconcile-db-"):]
	if _, err := shared.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatalf("create the scratch database: %v", err)
	}
	t.Cleanup(func() {
		_, _ = shared.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
	})
	base.Path = "/" + name
	dsn := base.String()
	if err := Migrate(dsn); err != nil {
		t.Fatalf("migrate the scratch database: %v", err)
	}
	pool, err := NewPool(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to the scratch database: %v", err)
	}
	t.Cleanup(pool.Close)
	return NewOutboxRepo(pool), pool
}

func insertScratchRow(ctx context.Context, t *testing.T, pool *Pool, objectID string) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(ctx, `INSERT INTO index_outbox (object_type, object_id, payload) VALUES ('campaign', $1, '{}') RETURNING id`,
		objectID).Scan(&id); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	return id
}

// Two pods superseding the same resource at once (#776 review). Pod A moves an X-Sync row H, and
// its sync_requested, onto B. Before A commits, a newer C lands and pod B runs its own pass. B
// must not be superseded onto C while A's move onto it is uncommitted: the sync flag A carries
// would land on a row that is never sent, and the X-Sync waiter following the chain to C would
// answer before the document was refreshed. A locks the replacement with the rows it replaces,
// so pod B skips them; once A commits, B is delivered with the flag.
func TestLiveConcurrentSupersessionKeepsTheSyncFlagOnARowThatIsSent(t *testing.T) {
	ctx := context.Background()
	repo, pool := scratchOutboxRepo(ctx, t)

	obj := reconcileUniqueID(t, "campaign")
	h := insertScratchRow(ctx, t, pool, obj)
	if _, err := pool.Exec(ctx, `UPDATE index_outbox SET attempts = 3, sync_requested = true WHERE id = $1`, h); err != nil {
		t.Fatalf("make H a stuck X-Sync row: %v", err)
	}
	b := insertScratchRow(ctx, t, pool, obj)

	// Pod A: the supersede statement runs, and its transaction stays open.
	txA, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin pod A: %v", err)
	}
	defer func() { _ = txA.Rollback(ctx) }()
	rows, err := txA.Query(ctx, supersedeQuery, supersedeBatch)
	if err != nil {
		t.Fatalf("pod A supersede: %v", err)
	}
	var moved int
	for rows.Next() {
		moved++
	}
	rows.Close()
	if rows.Err() != nil || moved != 1 {
		t.Fatalf("pod A moved %d rows (%v), want H onto B", moved, rows.Err())
	}

	// A newer row commits, and pod B runs its own pass while A is still open.
	c := insertScratchRow(ctx, t, pool, obj)
	passCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := repo.supersedeStuck(passCtx); err != nil {
		t.Fatalf("pod B supersede (must skip A's locked rows, not wait or fail): %v", err)
	}
	var bSuperseded bool
	if err := pool.QueryRow(ctx, `SELECT superseded_at IS NOT NULL FROM index_outbox WHERE id = $1`, b).Scan(&bSuperseded); err != nil {
		t.Fatalf("read B: %v", err)
	}
	if bSuperseded {
		t.Fatal("pod B superseded B onto C while pod A was moving H's sync flag onto B")
	}

	if err := txA.Commit(ctx); err != nil {
		t.Fatalf("commit pod A: %v", err)
	}

	// Every later pass delivers B (with the flag), then C.
	var delivered []int64
	var bSync bool
	for pass := 0; pass < 4; pass++ {
		if _, _, err := repo.DrainPendingIndexMessages(ctx, 0, time.Minute, func(_ context.Context, m *model.OutboxMessage) error {
			delivered = append(delivered, m.ID)
			if m.ID == b {
				bSync = m.SyncRequested
			}
			return nil
		}); err != nil {
			t.Fatalf("drain: %v", err)
		}
	}
	if len(delivered) != 2 || delivered[0] != b || delivered[1] != c {
		t.Fatalf("delivered %v, want B (%d) then C (%d)", delivered, b, c)
	}
	if !bSync {
		t.Fatal("B was delivered without the sync_requested it inherited from H")
	}
}

// A stuck resource is found from its tried head, and one pass takes at most supersedeBatch of
// them; the rest are worked through on later passes.
func TestLiveSupersedeIsBoundedPerPass(t *testing.T) {
	ctx := context.Background()
	repo, pool := scratchOutboxRepo(ctx, t)

	const resources = supersedeBatch + 5
	for i := 0; i < resources; i++ {
		obj := reconcileUniqueID(t, "campaign")
		head := insertScratchRow(ctx, t, pool, obj)
		if _, err := pool.Exec(ctx, `UPDATE index_outbox SET attempts = 1 WHERE id = $1`, head); err != nil {
			t.Fatalf("try the head: %v", err)
		}
		_ = insertScratchRow(ctx, t, pool, obj)
	}
	count := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM index_outbox WHERE superseded_at IS NOT NULL`).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}
	if err := repo.supersedeStuck(ctx); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	if got := count(); got != supersedeBatch {
		t.Fatalf("first pass superseded %d rows, want the batch bound %d", got, supersedeBatch)
	}
	if err := repo.supersedeStuck(ctx); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if got := count(); got != resources {
		t.Fatalf("after two passes %d rows superseded, want %d", got, resources)
	}
}
