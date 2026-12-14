// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dbtest_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/indexer"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres/dbtest"
)

// #776, the prod shape: a campaign's `created` row is delivered but never acknowledged, so it
// stays pending and is retried hourly, and the `deleted` queued behind it by the abandon is
// never sent. Query Service keeps listing the deleted campaign.
//
// This test uses only APIs that exist before the fix, so it can be run against a tree without
// it: there the delete is never delivered and the test fails on that assertion. With the fix the
// stuck `created` is superseded by the `deleted`, which is delivered on the next pass.
func TestLiveAStuckHeadDoesNotHoldBackTheResourcesDelete(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})

	campaign := dbtest.UniqueID(t, "campaign")
	created := insertOutboxRow(ctx, t, pool, campaign, indexer.ActionCreated)

	// The indexer never acknowledges the `created` (in prod: a reply this service did not
	// recognise as an acknowledgement); everything else is acknowledged.
	errNoAck := errors.New("indexer: lfx.index.campaign_brief not acknowledged")
	var delivered []int64
	deliver := func(_ context.Context, m *model.OutboxMessage) error {
		if m.ID == created {
			return errNoAck
		}
		delivered = append(delivered, m.ID)
		return nil
	}
	if _, _, err := repo.DrainPendingIndexMessages(ctx, 0, time.Minute, deliver); err != nil {
		t.Fatalf("first pass: %v", err)
	}

	// The abandon soft-deletes the campaign and queues its delete behind the stuck create.
	deleted := insertOutboxRow(ctx, t, pool, campaign, indexer.ActionDeleted)

	// Hourly retries: each pass finds the create's backoff over (as an hour later would) and
	// tries again.
	for pass := 0; pass < 3; pass++ {
		if _, err := pool.Exec(ctx, `UPDATE index_outbox SET last_attempt_at = clock_timestamp() - INTERVAL '2 hours'
			WHERE id = $1 AND last_attempt_at IS NOT NULL`, created); err != nil {
			t.Fatalf("age the create's last attempt: %v", err)
		}
		if _, _, err := repo.DrainPendingIndexMessages(ctx, 0, time.Minute, deliver); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}

	if !slices.Contains(delivered, deleted) {
		t.Fatalf("the delete (row %d) was never delivered: it is held behind the unacknowledged create (row %d); delivered %v",
			deleted, created, delivered)
	}
	var deletedPublished bool
	if err := pool.QueryRow(ctx, `SELECT published_at IS NOT NULL FROM index_outbox WHERE id = $1`, deleted).Scan(&deletedPublished); err != nil {
		t.Fatalf("read the delete: %v", err)
	}
	if !deletedPublished {
		t.Fatalf("the delete (row %d) was delivered but not retired", deleted)
	}

	var (
		supersededAt, published, failed bool
		supersededBy                    *int64
	)
	if err := pool.QueryRow(ctx, `SELECT superseded_at IS NOT NULL, superseded_by, published_at IS NOT NULL, failed_at IS NOT NULL
		FROM index_outbox WHERE id = $1`, created).Scan(&supersededAt, &supersededBy, &published, &failed); err != nil {
		t.Fatalf("read the create: %v", err)
	}
	if !supersededAt || supersededBy == nil || *supersededBy != deleted {
		t.Fatalf("the create (row %d): superseded_at set = %v, superseded_by = %v, want superseded by the delete (row %d)",
			created, supersededAt, supersededBy, deleted)
	}
	if published || failed {
		t.Fatalf("the create (row %d) was marked published=%v failed=%v; a superseded row is neither", created, published, failed)
	}
}
