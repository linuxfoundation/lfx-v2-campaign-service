// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dbtest_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres/dbtest"
)

// A binary that predates 000061 treats every row with published_at NULL as pending, so a failed
// row left that way after the down migration would be retried for good and hold back its
// resource's later rows. The down migration retires failed rows first.
func TestLiveMigration000061DownRetiresFailedRows(t *testing.T) {
	_ = dbtest.Pool(t)
	ctx := context.Background()

	dsn := freshDatabase(ctx, t)
	m := newMigrator(t, dsn)
	if err := m.Migrate(61); err != nil {
		t.Fatalf("migrate to 61: %s", dbtest.SafeDSNErrFor(dsn, err))
	}

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to the scratch database: %s", dbtest.SafeDSNErrFor(dsn, err))
	}
	defer func() { _ = conn.Close(ctx) }()

	var failed, pending, published int64
	for _, seed := range []struct {
		id  *int64
		sql string
	}{
		{&published, `INSERT INTO index_outbox (object_type, object_id, payload, published_at)
			VALUES ('brief', 'b1', '{}', clock_timestamp() - INTERVAL '1 hour') RETURNING id`},
		{&failed, `INSERT INTO index_outbox (object_type, object_id, payload, failed_at)
			VALUES ('brief', 'b1', '{}', clock_timestamp() - INTERVAL '1 minute') RETURNING id`},
		{&pending, `INSERT INTO index_outbox (object_type, object_id, payload)
			VALUES ('brief', 'b1', '{}') RETURNING id`},
	} {
		if err := conn.QueryRow(ctx, seed.sql).Scan(seed.id); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	var publishedBefore time.Time
	if err := conn.QueryRow(ctx, `SELECT published_at FROM index_outbox WHERE id = $1`, published).Scan(&publishedBefore); err != nil {
		t.Fatalf("read the published row: %v", err)
	}

	if err := m.Migrate(60); err != nil {
		t.Fatalf("migrate down to 60: %s", dbtest.SafeDSNErrFor(dsn, err))
	}

	var stillPending []int64
	rows, err := conn.Query(ctx, `SELECT id FROM index_outbox WHERE published_at IS NULL ORDER BY id`)
	if err != nil {
		t.Fatalf("read pending rows: %v", err)
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		stillPending = append(stillPending, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read pending rows: %v", err)
	}
	if len(stillPending) != 1 || stillPending[0] != pending {
		t.Fatalf("pending rows after the down migration = %v, want only the never-sent row %d", stillPending, pending)
	}
	var publishedAfter time.Time
	if err := conn.QueryRow(ctx, `SELECT published_at FROM index_outbox WHERE id = $1`, published).Scan(&publishedAfter); err != nil {
		t.Fatalf("read the published row: %v", err)
	}
	if !publishedAfter.Equal(publishedBefore) {
		t.Fatalf("published row's published_at changed from %v to %v", publishedBefore, publishedAfter)
	}
}
