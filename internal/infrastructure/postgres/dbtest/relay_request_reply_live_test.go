// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dbtest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	natsserver "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/indexer"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres/dbtest"
)

// The relay drains EVERY pending row in the table, so these tests run in a scratch database:
// against the shared one they would retire or fail other tests' rows.
func scratchOutboxPool(ctx context.Context, t *testing.T) *pgxpool.Pool {
	t.Helper()
	_ = dbtest.Pool(t) // skip (or fail on CI) exactly as every live test does when unconfigured
	dsn := freshDatabase(ctx, t)
	if err := postgres.Migrate(dsn); err != nil {
		t.Fatalf("migrate the scratch database: %s", dbtest.SafeDSNErrFor(dsn, err))
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to the scratch database: %s", dbtest.SafeDSNErrFor(dsn, err))
	}
	t.Cleanup(pool.Close) // before freshDatabase's drop
	return pool
}

// indexerStub answers lfx.indexer.index.> with reply(payload), or not at all when reply returns
// "", and counts lfx.index.> traffic.
type indexerStub struct {
	mu       sync.Mutex
	subjects []string
	payloads [][]byte
	legacy   int
	nc       *nats.Conn
}

func startIndexerStub(t *testing.T, reply func(payload []byte) string) (string, *indexerStub) {
	t.Helper()
	opts := natsserver.DefaultTestOptions
	opts.Port = -1
	s := natsserver.RunServer(&opts)
	t.Cleanup(s.Shutdown)

	nc, err := nats.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect the indexer stub: %v", err)
	}
	t.Cleanup(nc.Close)
	stub := &indexerStub{nc: nc}
	if _, err := nc.Subscribe("lfx.indexer.index.>", func(m *nats.Msg) {
		stub.mu.Lock()
		stub.subjects = append(stub.subjects, m.Subject)
		stub.payloads = append(stub.payloads, append([]byte(nil), m.Data...))
		stub.mu.Unlock()
		if body := reply(m.Data); body != "" {
			_ = m.Respond([]byte(body))
		}
	}); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if _, err := nc.Subscribe("lfx.index.>", func(m *nats.Msg) {
		stub.mu.Lock()
		stub.legacy++
		stub.mu.Unlock()
		_ = m.Respond([]byte("OK"))
	}); err != nil {
		t.Fatalf("subscribe legacy: %v", err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	return s.ClientURL(), stub
}

func (s *indexerStub) snapshot(t *testing.T) ([]string, [][]byte, int) {
	t.Helper()
	if err := s.nc.Flush(); err != nil {
		t.Fatalf("flush the indexer stub: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.subjects...), append([][]byte(nil), s.payloads...), s.legacy
}

func requestReplyPublisher(t *testing.T, url string) indexer.RawPublisher {
	t.Helper()
	p, err := indexer.NewNATSPublisher(url, indexer.WithRequestReply(5*time.Second))
	if err != nil {
		t.Fatalf("publisher: %v", err)
	}
	t.Cleanup(p.Close)
	rp, ok := p.(indexer.RawPublisher)
	if !ok {
		t.Fatal("the NATS publisher must support raw publishing")
	}
	return rp
}

// A write commits its outbox row, the process dies before anything publishes it, and a new
// relay delivers it over request/reply: the row is retired only after the indexer's OK, and
// nothing reaches lfx.index.*.
func TestLiveRelayDeliversACommittedRowOverRequestReply(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	url, stub := startIndexerStub(t, func([]byte) string { return "OK" })

	project := dbtest.UniqueID(t, "proj")
	created, err := newBriefRepo(pool).CreateBrief(ctx, draftBrief(project, dbtest.UniqueID(t, "slug")),
		func(b *model.CampaignBrief) ([]byte, error) {
			return json.Marshal(indexer.NewTransaction(indexer.ActionCreated, indexer.ObjectTypeBrief, b.ID, b.ProjectID, "",
				indexer.BriefDoc{ID: b.ID, ProjectID: b.ProjectID, Version: b.Version}, b.EventSlug))
		})
	if err != nil {
		t.Fatalf("create brief: %v", err)
	}

	// No relay ran: this is the crash after commit.
	relay := indexer.NewRelay(postgres.NewOutboxRepo(&postgres.Pool{Pool: pool}), requestReplyPublisher(t, url), "Bearer service-token")
	relay.Start()
	t.Cleanup(func() { relay.Stop(time.Second) })

	deadline := time.Now().Add(10 * time.Second)
	for {
		var published bool
		if err := pool.QueryRow(ctx, `SELECT published_at IS NOT NULL FROM index_outbox WHERE object_id = $1`, created.ID).Scan(&published); err != nil {
			t.Fatalf("read the outbox row: %v", err)
		}
		if published {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the committed row was not published over request/reply")
		}
		time.Sleep(50 * time.Millisecond)
	}

	subjects, payloads, legacy := stub.snapshot(t)
	if len(subjects) != 1 || subjects[0] != "lfx.indexer.index.campaign_brief" {
		t.Fatalf("subjects = %v, want one request on lfx.indexer.index.campaign_brief", subjects)
	}
	if legacy != 0 {
		t.Fatalf("%d messages reached lfx.index.*; the request/reply relay must not use it", legacy)
	}
	var msg struct {
		Action  string            `json:"action"`
		Headers map[string]string `json:"headers"`
	}
	if err := json.Unmarshal(payloads[0], &msg); err != nil {
		t.Fatalf("decode the request: %v", err)
	}
	if msg.Action != "created" || msg.Headers["authorization"] != "Bearer service-token" {
		t.Fatalf("request = %+v, want the stored create with the service credential stamped", msg)
	}
}

// captureErrors records ERROR log lines for the duration of one test.
type captureErrors struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *captureErrors) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *captureErrors) lines(substr string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, line := range strings.Split(c.buf.String(), "\n") {
		if strings.Contains(line, substr) {
			n++
		}
	}
	return n
}

// A rejected row moves to failed with one ERROR line, is never claimed again, stops blocking
// its resource's later row, and survives the prune.
func TestLiveRejectedRowMovesToFailedAndUnblocksItsSuccessor(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	url, stub := startIndexerStub(t, func(payload []byte) string {
		if strings.Contains(string(payload), `"action":"created"`) {
			return "ERROR: rejected: index: invalid indexing_config"
		}
		return "OK"
	})

	objectID := dbtest.UniqueID(t, "brief")
	var ids [2]int64
	for i, action := range []string{indexer.ActionCreated, indexer.ActionUpdated} {
		payload, err := json.Marshal(indexer.NewTransaction(action, indexer.ObjectTypeBrief, objectID, "cncf", "Bearer t", map[string]any{"id": objectID}))
		if err != nil {
			t.Fatalf("payload: %v", err)
		}
		if err := pool.QueryRow(ctx, `INSERT INTO index_outbox (object_type, object_id, payload) VALUES ($1, $2, $3) RETURNING id`,
			indexer.ObjectTypeBrief, objectID, payload).Scan(&ids[i]); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}

	logs := &captureErrors{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})
	pub := requestReplyPublisher(t, url)
	deliver := func(ctx context.Context, m *model.OutboxMessage) error {
		return pub.PublishRaw(ctx, m.ObjectType, m.ObjectID, m.Payload)
	}
	type row struct {
		failed, published bool
		lastError         string
	}
	read := func(id int64) row {
		var r row
		if err := pool.QueryRow(ctx, `SELECT failed_at IS NOT NULL, published_at IS NOT NULL, COALESCE(last_error, '') FROM index_outbox WHERE id = $1`, id).
			Scan(&r.failed, &r.published, &r.lastError); err != nil {
			t.Fatalf("read row %d: %v", id, err)
		}
		return r
	}

	// Pass 1 claims only the head: the update is still blocked behind the pending create.
	if n, rejected, err := repo.DrainPendingIndexMessages(ctx, 0, 0, deliver); err != nil || n != 0 || rejected != 1 {
		t.Fatalf("pass 1 = (%d, %d, %v), want (0, 1, nil)", n, rejected, err)
	}
	if r := read(ids[0]); !r.failed || r.published || !strings.Contains(r.lastError, "rejected") {
		t.Fatalf("head after a rejection = %+v, want failed with the reason kept", r)
	}
	if r := read(ids[1]); r.failed || r.published {
		t.Fatalf("successor after pass 1 = %+v, want still pending", r)
	}
	if got := logs.lines("moved to failed"); got != 1 {
		t.Fatalf("%d ERROR lines after one rejection, want exactly 1:\n%s", got, logs.buf.String())
	}

	// Pass 2: the failed head no longer blocks, and is not sent again.
	if n, rejected, err := repo.DrainPendingIndexMessages(ctx, 0, 0, deliver); err != nil || n != 1 || rejected != 0 {
		t.Fatalf("pass 2 = (%d, %d, %v), want (1, 0, nil)", n, rejected, err)
	}
	if r := read(ids[1]); !r.published {
		t.Fatalf("successor after pass 2 = %+v, want published", r)
	}
	if n, rejected, err := repo.DrainPendingIndexMessages(ctx, 0, 0, deliver); err != nil || n != 0 || rejected != 0 {
		t.Fatalf("pass 3 = (%d, %d, %v), want (0, 0, nil)", n, rejected, err)
	}
	if subjects, _, _ := stub.snapshot(t); len(subjects) != 2 {
		t.Fatalf("%d requests, want 2: a failed row must not be sent again", len(subjects))
	}
	if got := logs.lines("moved to failed"); got != 1 {
		t.Fatalf("%d ERROR lines after three passes, want still 1", got)
	}

	// The prune deletes delivered history only; the failed row stays for inspection.
	time.Sleep(10 * time.Millisecond)
	if _, err := repo.PrunePublishedIndexMessages(ctx, time.Millisecond, 0); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if r := read(ids[0]); !r.failed {
		t.Fatalf("failed row after prune = %+v, want kept", r)
	}
}

// A rejection settled after this pod's lease passed to a peer moves nothing, so it must not be
// counted: the count tells the relay to drain again at once.
func TestLiveRejectionAfterLosingTheLeaseIsNotCounted(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)

	objectID := dbtest.UniqueID(t, "brief")
	payload, err := json.Marshal(indexer.NewTransaction(indexer.ActionUpdated, indexer.ObjectTypeBrief, objectID, "cncf", "Bearer t", map[string]any{"id": objectID}))
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	var id int64
	if err := pool.QueryRow(ctx, `INSERT INTO index_outbox (object_type, object_id, payload) VALUES ($1, $2, $3) RETURNING id`,
		indexer.ObjectTypeBrief, objectID, payload).Scan(&id); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})
	n, rejected, err := repo.DrainPendingIndexMessages(ctx, 0, 0, func(ctx context.Context, m *model.OutboxMessage) error {
		if _, err := pool.Exec(ctx, `UPDATE index_outbox SET leased_by = 'peer' WHERE id = $1`, m.ID); err != nil {
			t.Fatalf("hand the lease to a peer: %v", err)
		}
		return fmt.Errorf("indexer: %w", model.ErrIndexMessageRejected)
	})
	if err != nil || n != 0 || rejected != 0 {
		t.Fatalf("drain = (%d, %d, %v), want (0, 0, nil): this pod moved nothing", n, rejected, err)
	}
	var failed bool
	if err := pool.QueryRow(ctx, `SELECT failed_at IS NOT NULL FROM index_outbox WHERE id = $1`, id).Scan(&failed); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if failed {
		t.Fatal("the peer's row was moved to failed")
	}
}

// A shutdown cancels a request the indexer may still be applying. The row records the attempt
// but keeps the lease the relay claimed it with, so no pod resends it, or lets the resource's
// next row through, before the indexer has given up on the first attempt.
func TestLiveAbandonedRequestKeepsItsLease(t *testing.T) {
	ctx := context.Background()
	pool := scratchOutboxPool(ctx, t)
	url, stub := startIndexerStub(t, func([]byte) string { return "" })

	objectID := dbtest.UniqueID(t, "brief")
	payload, err := json.Marshal(indexer.NewTransaction(indexer.ActionUpdated, indexer.ObjectTypeBrief, objectID, "cncf", "Bearer t", map[string]any{"id": objectID}))
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	var id int64
	if err := pool.QueryRow(ctx, `INSERT INTO index_outbox (object_type, object_id, payload) VALUES ($1, $2, $3) RETURNING id`,
		indexer.ObjectTypeBrief, objectID, payload).Scan(&id); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	repo := postgres.NewOutboxRepo(&postgres.Pool{Pool: pool})
	pub := requestReplyPublisher(t, url)
	const lease = 400 * time.Second
	passCtx, stop := context.WithCancel(ctx)
	time.AfterFunc(300*time.Millisecond, stop)
	if n, rejected, err := repo.DrainPendingIndexMessages(passCtx, 0, lease, func(ctx context.Context, m *model.OutboxMessage) error {
		return pub.PublishRaw(ctx, m.ObjectType, m.ObjectID, m.Payload)
	}); err != nil || n != 0 || rejected != 0 {
		t.Fatalf("drain = (%d, %d, %v), want (0, 0, nil)", n, rejected, err)
	}

	var (
		attempts  int
		leftSecs  float64
		lastError string
	)
	if err := pool.QueryRow(ctx, `SELECT attempts, COALESCE(EXTRACT(EPOCH FROM leased_until - clock_timestamp()), 0)::float8, COALESCE(last_error, '')
		FROM index_outbox WHERE id = $1`, id).Scan(&attempts, &leftSecs, &lastError); err != nil {
		t.Fatalf("read the row: %v", err)
	}
	if attempts != 1 || !strings.Contains(lastError, "abandoned") {
		t.Fatalf("attempts = %d, last_error = %q; want the abandoned attempt recorded", attempts, lastError)
	}
	if leftSecs < (lease - 10*time.Second).Seconds() {
		t.Fatalf("lease has %.0fs left, want the relay's %s lease kept", leftSecs, lease)
	}

	called := false
	if n, _, err := repo.DrainPendingIndexMessages(ctx, 0, 0, func(context.Context, *model.OutboxMessage) error {
		called = true
		return nil
	}); err != nil || n != 0 || called {
		t.Fatalf("second drain = (%d, %v, delivered=%v), want the leased row left alone", n, err, called)
	}
	if subjects, _, _ := stub.snapshot(t); len(subjects) != 1 {
		t.Fatalf("%d requests, want exactly the abandoned one", len(subjects))
	}
}
