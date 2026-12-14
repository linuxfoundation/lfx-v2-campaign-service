// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// OutboxRepo reads and retires index-outbox rows. Rows are WRITTEN by the repositories that own
// the resource, inside the same transaction as the resource itself — that co-commit is the whole
// point, so there is no standalone "enqueue" here for a caller to reach for by mistake.
type OutboxRepo struct {
	db *Pool
}

// NewOutboxRepo constructs an OutboxRepo.
func NewOutboxRepo(db *Pool) *OutboxRepo { return &OutboxRepo{db: db} }

// drainClaimQuery claims a batch of unpublished rows for THIS pod, at most ONE per resource.
//
// The claim is a SHORT transaction that stamps a lease and commits. Publishing then happens with
// NO transaction and NO pool connection held — see DrainPendingIndexMessages for why that
// restructuring was required.
//
// Three properties have to hold together, and the naive "oldest N pending" query provides none
// of them:
//
//  1. EXCLUSIVITY. FOR UPDATE SKIP LOCKED makes the claim itself atomic between concurrent
//     pods, but its row locks end when this short transaction commits — long before the publish.
//     The leased_until stamp is what carries exclusivity across the publish: a row is claimable
//     only when its lease is absent or EXPIRED, so a second pod cannot take a row this pod is
//     still publishing. An expiry (rather than a permanent flag) is what makes a crashed pod
//     recoverable: its rows become claimable again instead of wedging their resource forever.
//
//  2. PER-RESOURCE ORDER. Exclusivity alone is not enough: SKIP LOCKED will happily skip an
//     older locked row for object X and hand this pod a NEWER row for the same X, publishing
//     the update before the create. The NOT EXISTS predicate is what prevents that — a row is
//     claimable only when no older pending row exists for the same (object_type, object_id).
//     One message per resource per pass; the next pass takes the successor. A failed delivery
//     therefore blocks only its OWN resource, which is the correct behaviour: publishing past
//     it would reorder that resource's history.
//
//     The predecessor subquery deliberately does NOT filter on the lease. An older row that is
//     currently LEASED by another pod is in-flight, not absent, so it must still block its
//     successor — otherwise this pod would publish the update while the peer is still publishing
//     the create, which is exactly the reordering this predicate exists to prevent. "Older
//     pending row exists" is the correct test regardless of who holds it.
//
//  3. NO STARVATION BY POISON MESSAGES. Blocking one resource is only acceptable if it stays
//     confined to that resource. `attempts` was recorded but never affected ELIGIBILITY, so a
//     row that can never be delivered was re-selected on EVERY pass — and once enough of them
//     accumulate as the oldest resource heads they consume the whole batch, starving every
//     newer write in the table. The last_attempt_at predicate applies exponential backoff, so a
//     persistently failing row yields its slot. Measured on 50 poison heads plus one new write:
//     without backoff the batch was 50 poison rows and the new write was never indexed; with
//     backoff the batch was the new write alone.
//
// The backoff uses clock_timestamp(), NOT now(). now() is TRANSACTION-START time (the same trap
// that makes created_at unusable for ordering, below), and the drain holds ONE transaction open
// across the entire pass. Stamping a failure with now() would record when the PASS began rather
// than when the attempt failed, and comparing against now() would test a clock frozen at pass
// start — both understating the wait by up to the pass duration, in the direction that reopens
// the starvation this predicate exists to close.
//
// Ordering is by id, NOT created_at. created_at defaults to now(), which in PostgreSQL is
// TRANSACTION-START time — a transaction that began earlier but committed its write later gets
// an EARLIER created_at, so sorting by it can invert the committed order. id comes from a
// BIGSERIAL assigned at INSERT, which does not have that inversion.
// The lease is stamped in the SAME statement that selects the rows, so the claim is atomic: a
// concurrent pod either sees the lease or is excluded by SKIP LOCKED, never neither. Splitting
// the SELECT and the UPDATE would leave a window where two pods both read an unleased row.
//
// FAILED rows (failed_at set, see markFailedSQL) are skipped by BOTH the claim and the
// predecessor check: the indexer rejected them, a retry fails identically, and the contract's
// answer is to drop them so the resource's later rows proceed. Both predicates hold whether or
// not request/reply is switched on, so every pod of one release agrees on what a failed row is.
//
// SUPERSEDED rows (superseded_at set, see supersedeQuery) are skipped by both as well: a newer
// row for the same resource carries their content, so they no longer block it.
//
// $5 is the PUBLISH SPACING, NULL for none: a row is claimable only when no row for its resource
// was published within it. A legacy-subject row is retired on JetStream's PubAck, before the
// indexer applies it, and the indexer's stream consumer applies messages concurrently and
// redelivers a failed one, so a resource's next row sent right behind it could be applied first
// (#776). The spacing lives in the shared table, not in one relay's loop, so it holds across
// replicas and across a pass that ran long. See DrainPendingIndexMessagesSpaced.
//
// $5 is the PUBLISH SPACING, NULL for none: a row is claimable only when no row for its resource
// was published within it. A legacy-subject row is retired on JetStream's PubAck, before the
// indexer applies it, and the indexer's stream consumer applies messages concurrently and
// redelivers a failed one, so a resource's next row sent right behind it could be applied first
// (#776). The spacing lives in the shared table, not in one relay's loop, so it holds across
// replicas and across a pass that ran long. See DrainPendingIndexMessagesSpaced.
//
// $4 narrows the claim to the given ids, for an X-Sync request sending its own rows (see
// DeliverIndexMessagesByID); the relay passes NULL. It is a filter on the SAME query, not a
// second one, so both senders agree on eligibility and on the predecessor rule: an X-Sync row
// is claimable only when the relay could have claimed it.
const drainClaimQuery = `WITH claimable AS (
	SELECT o.id
	FROM index_outbox o
	WHERE o.published_at IS NULL
	  AND o.failed_at IS NULL
	  AND o.superseded_at IS NULL
	  AND ($4::bigint[] IS NULL OR o.id = ANY($4::bigint[]))
	  AND (o.leased_until IS NULL OR o.leased_until < clock_timestamp())
	  AND (
	      o.last_attempt_at IS NULL
	      OR o.last_attempt_at < clock_timestamp() - LEAST(
	             POWER(2, LEAST(o.attempts, ` + maxBackoffShiftSQL + `))::int,
	             ` + maxBackoffSecondsSQL + `
	         ) * INTERVAL '1 second'
	  )
	  AND NOT EXISTS (
	      SELECT 1 FROM index_outbox p
	      WHERE p.published_at IS NULL
	        AND p.failed_at IS NULL
	        AND p.superseded_at IS NULL
	        AND p.object_type = o.object_type
	        AND p.object_id = o.object_id
	        AND p.id < o.id
	  )
	  AND (
	      $5::interval IS NULL
	      OR NOT EXISTS (
	          SELECT 1 FROM index_outbox q
	          WHERE q.published_at IS NOT NULL
	            AND q.object_type = o.object_type
	            AND q.object_id = o.object_id
	            AND q.published_at > clock_timestamp() - $5::interval
	      )
	  )
	  AND (
	      $5::interval IS NULL
	      OR NOT EXISTS (
	          SELECT 1 FROM index_outbox q
	          WHERE q.published_at IS NOT NULL
	            AND q.object_type = o.object_type
	            AND q.object_id = o.object_id
	            AND q.published_at > clock_timestamp() - $5::interval
	      )
	  )
	ORDER BY o.id ASC
	LIMIT $1
	FOR UPDATE SKIP LOCKED
)
UPDATE index_outbox o
SET leased_until = clock_timestamp() + ($2::text)::interval,
    leased_by    = $3
FROM claimable c
WHERE o.id = c.id
RETURNING o.id, o.object_type, o.object_id, o.payload, o.attempts, o.sync_requested, o.leased_until`

// supersedeQuery retires the pending rows that a newer pending row for the same resource makes
// redundant, so a head row that keeps failing cannot hold its resource's later rows forever
// (#776).
//
// The per-resource order in drainClaimQuery is right while the head row is merely in flight, and
// wrong once it is stuck: a `created` that the indexer applies but never acknowledges in time is
// retried hourly for ever, and the `deleted` queued behind it is never sent, so the Query
// Service keeps listing a resource that no longer exists. Collapsing is safe because every
// payload is a full snapshot (created/updated carry the whole document, deleted is terminal) and
// the indexer overwrites the document by object id, accepting an `updated` or `deleted` for an
// object whose `created` it never saw. Sending only the newest row therefore reaches the state
// the whole sequence would.
//
// The rule, per (object_type, object_id) among rows that are pending (not published, failed or
// already superseded):
//
//   - it applies only when the OLDEST pending row has failed delivery at least once
//     (attempts > 0). A head that has never been tried is not stuck, and the normal path keeps
//     delivering every action in order, so the indexer's per-action events are unchanged.
//   - every pending row older than the NEWEST one is superseded by it (superseded_by), the
//     middle rows included: they are older snapshots of the same resource.
//   - a row under a live lease is never superseded: it is in flight (or abandoned, with a lease
//     that outlasts the indexer's own timeout), and the predecessor rule keeps blocking on it
//     exactly as before. It is superseded on a later pass once its lease is gone.
//   - failed rows are never touched (never clear or reinterpret failed_at), and published_at
//     stays NULL: a superseded row was not delivered, and saying so is what the column is for.
//
// It runs in its own short transaction just before the relay's claim (see claimBatch; never
// before an X-Sync claim), so the newest row is claimable in the same pass.
//
// BOUNDED: it starts from pending rows that have been tried (attempts > 0, a partial index in
// migration 000065, so a healthy backlog of untried rows costs nothing), keeps those that are
// their resource's head and have a newer pending row, and takes at most supersedeBatch of them
// in id order. A larger set of stuck resources is worked through over later passes.
//
// CONCURRENCY: the REPLACEMENT row is locked along with the rows it replaces, all with SKIP
// LOCKED, and the replacement must still be pending when locked. So while one pod moves rows
// (and their sync_requested) onto a replacement, no other pod can supersede that replacement
// onto a newer row; it takes it on a later pass, after the commit, flag included. SKIP LOCKED
// never waits, so two pods running it at once neither deadlock nor block each other. The lease
// and pending predicates are re-checked on the locked row versions, so a row a peer leased or
// superseded between the scan and the lock is left alone.
//
// sync_requested moves in the SAME statement as the supersession (the inherited CTE), onto a
// row this statement holds locked and that is not superseded, so an X-Sync request's sync is
// never left on a row that will not be sent.
const supersedeQuery = `WITH heads AS (
	SELECT h.object_type, h.object_id
	FROM index_outbox h
	WHERE h.published_at IS NULL
	  AND h.failed_at IS NULL
	  AND h.superseded_at IS NULL
	  AND h.attempts > 0
	  AND NOT EXISTS (
	      SELECT 1 FROM index_outbox p
	      WHERE p.published_at IS NULL
	        AND p.failed_at IS NULL
	        AND p.superseded_at IS NULL
	        AND p.object_type = h.object_type
	        AND p.object_id = h.object_id
	        AND p.id < h.id
	  )
	  AND EXISTS (
	      SELECT 1 FROM index_outbox n
	      WHERE n.published_at IS NULL
	        AND n.failed_at IS NULL
	        AND n.superseded_at IS NULL
	        AND n.object_type = h.object_type
	        AND n.object_id = h.object_id
	        AND n.id > h.id
	  )
	ORDER BY h.id
	LIMIT $1
),
stuck AS (
	SELECT hd.object_type, hd.object_id, nw.id AS newest_id
	FROM heads hd
	CROSS JOIN LATERAL (
		SELECT n.id FROM index_outbox n
		WHERE n.published_at IS NULL
		  AND n.failed_at IS NULL
		  AND n.superseded_at IS NULL
		  AND n.object_type = hd.object_type
		  AND n.object_id = hd.object_id
		ORDER BY n.id DESC
		LIMIT 1
	) nw
),
replacement AS (
	SELECT n.id
	FROM index_outbox n
	JOIN stuck s ON n.id = s.newest_id
	WHERE n.published_at IS NULL
	  AND n.failed_at IS NULL
	  AND n.superseded_at IS NULL
	ORDER BY n.id
	FOR UPDATE OF n SKIP LOCKED
),
doomed AS (
	SELECT o.id, s.newest_id
	FROM index_outbox o
	JOIN stuck s ON s.object_type = o.object_type AND s.object_id = o.object_id
	JOIN replacement r ON r.id = s.newest_id
	WHERE o.id < s.newest_id
	  AND o.published_at IS NULL
	  AND o.failed_at IS NULL
	  AND o.superseded_at IS NULL
	  AND (o.leased_until IS NULL OR o.leased_until < clock_timestamp())
	ORDER BY o.id
	FOR UPDATE OF o SKIP LOCKED
),
moved AS (
	UPDATE index_outbox o
	SET superseded_at = clock_timestamp(),
	    superseded_by = d.newest_id,
	    leased_until  = NULL,
	    leased_by     = NULL
	FROM doomed d
	WHERE o.id = d.id
	RETURNING o.id, o.object_type, o.object_id, o.attempts, COALESCE(o.last_error, '') AS last_error,
	          o.sync_requested, d.newest_id
),
inherited AS (
	UPDATE index_outbox n
	SET sync_requested = true
	WHERE n.id IN (SELECT m.newest_id FROM moved m WHERE m.sync_requested)
	  AND n.sync_requested = false
	  AND n.superseded_at IS NULL
	RETURNING n.id
)
SELECT id, object_type, object_id, attempts, last_error, sync_requested, newest_id FROM moved`

// supersedeBatch bounds how many stuck resources one supersede pass takes.
const supersedeBatch = 100

// supersededRow is one row supersedeQuery retired.
type supersededRow struct {
	id, newestID  int64
	objectType    string
	objectID      string
	attempts      int
	lastError     string
	syncRequested bool
}

// supersedeStuck runs supersedeQuery in its own short transaction and logs every row it retired.
func (r *OutboxRepo) supersedeStuck(ctx context.Context) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("supersede stuck index messages: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, supersedeQuery, supersedeBatch)
	if err != nil {
		return fmt.Errorf("supersede stuck index messages: %w", err)
	}
	var retired []supersededRow
	for rows.Next() {
		var row supersededRow
		if serr := rows.Scan(&row.id, &row.objectType, &row.objectID, &row.attempts, &row.lastError, &row.syncRequested, &row.newestID); serr != nil {
			rows.Close()
			return fmt.Errorf("scan superseded index message: %w", serr)
		}
		retired = append(retired, row)
	}
	rows.Close()
	if rerr := rows.Err(); rerr != nil {
		return fmt.Errorf("iterate superseded index messages: %w", rerr)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("supersede stuck index messages: commit: %w", err)
	}
	for _, row := range retired {
		// One line per retired row, so the resource and the failure that stuck it are on record.
		slog.WarnContext(ctx, "index message superseded by a newer message for the same resource",
			"message_id", row.id, "superseded_by", row.newestID,
			"object_type", row.objectType, "object_id", row.objectID,
			"attempts", row.attempts, "last_error", row.lastError)
	}
	return nil
}

// Backoff bounds, inlined into drainClaimQuery. A failed row waits 2^attempts seconds before it
// is eligible again, capped so a long-failing message still retries roughly hourly rather than
// receding forever — the outage it is waiting out may end at any time.
//
// The shift is capped SEPARATELY from the seconds because POWER(2, n) overflows int well before
// the seconds cap would bite: attempts is unbounded, so 2^60 must never be evaluated.
const (
	maxBackoffShiftSQL   = "12"   // 2^12 = 4096s, past the seconds cap below
	maxBackoffSecondsSQL = "3600" // retry a persistently failing row at most hourly
)

// defaultOutboxBatch bounds one relay pass. Small: the relay runs frequently, and a large batch
// would hold a slow publish open while newer rows queue behind it.
const defaultOutboxBatch = 50

// leaseDuration is the SHORTEST lease a claim stays exclusive for (see claimLease). The relay
// passes a lease sized to its own pass, which grows with the request wait when request/reply is
// on; this floor is the switch-off lease.
//
// It must COMFORTABLY EXCEED the worst-case publish of a whole batch, or a lease expires while
// this pod is still working and a peer republishes rows behind it. The relay bounds its
// switch-off pass at its relayPassTimeout, mirrored below, and the settle after the last publish
// adds up to settleTimeout; 60s covers both with room to spare. The number is duplicated rather than
// imported because this package must not depend on indexer (the dependency runs the other way,
// as TestIndexObjectTypesMatchTheIndexer records for the object types);
// TestClaimStampsALeaseThatOutlastsAPass pins the relationship on this side.
//
// The cost of a longer lease is recovery latency: a CRASHED pod's rows, rows a pass claimed but
// ran out of budget to start, and rows whose request a shutdown abandoned, sit until the lease
// expires. A bounded delay against a 15s relay interval (minutes with request/reply on) is
// strictly better than the alternative failure — two pods publishing one resource out of order.
const leaseDuration = 60 * time.Second

// claimLease is the lease a claim stamps: the caller's, but never less than leaseDuration.
func claimLease(lease time.Duration) time.Duration { return max(lease, leaseDuration) }

// relayPassBudget mirrors the indexer's relayPassTimeout — the longest a switch-off drain pass
// can run, and therefore the longest a row claimed under the floor lease can be mid-publish.
// Duplicated for the reason given above; if the relay's switch-off bound grows past this,
// leaseDuration must grow with it.
const relayPassBudget = 30 * time.Second

// settleTimeout bounds the short transaction that records one publish outcome. It runs on a
// context detached from the pass, so it needs its own bound: without one a wedged database at
// shutdown could hang the relay past the budget Relay.Stop enforces.
const settleTimeout = 5 * time.Second

// leaseOwner identifies this process in leased_by. HOSTNAME is the pod name under Kubernetes,
// which is what an operator needs to find the replica holding a stuck resource. The PID suffix
// keeps two processes on one host (tests, local runs) distinct.
//
// Correctness does not depend on this being unique — the lease guard also requires an unexpired
// leased_until, and rows are claimed under SKIP LOCKED — but a collision would make the
// diagnostic misleading, which is the whole reason the column exists.
func leaseOwner() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	return fmt.Sprintf("%s/%d", host, os.Getpid())
}

// DrainPendingIndexMessages claims a batch of unpublished messages and publishes each one
// through deliver, retiring only what deliver confirms.
//
// The claim is what makes this correct with MULTIPLE REPLICAS. An unclaimed read let every pod
// load the SAME batch, so a slow pod could publish an earlier `updated` after a faster one had
// already published the later `deleted` for that brief — resurrecting an archived document and
// reopening the very race the outbox exists to close. Rolling deploys make this routine, not
// exotic: two pods overlap by design.
//
// SELECT ... FOR UPDATE SKIP LOCKED gives each pod a DISJOINT batch, and the row locks are held
// for the whole pass — through the publish and the retire — so no other replica can process
// those rows until this transaction ends. SKIP LOCKED (rather than plain FOR UPDATE) means a
// second pod moves on to unclaimed work instead of blocking behind this one.
//
// deliver returning an error leaves the row PENDING, with the failure recorded, for a later
// pass — unless the error is model.ErrIndexMessageRejected, which moves the row to failed (see
// markFailedSQL), or model.ErrIndexDeliveryAbandoned, which keeps the row's lease (see
// recordAbandonedSQL). A pass that dies mid-flight rolls back and the rows simply return to the
// pool.
//
// lease is how long the claim stays exclusive; claimLease raises it to at least leaseDuration.
//
// rejected counts rows moved to failed. They are not published, but they no longer block their
// resource, so the caller can drain again at once.
func (r *OutboxRepo) DrainPendingIndexMessages(
	ctx context.Context,
	limit int,
	lease time.Duration,
	deliver func(context.Context, *model.OutboxMessage) error,
) (published, rejected int, err error) {
	return r.DrainPendingIndexMessagesSpaced(ctx, limit, lease, 0, deliver)
}

// DrainPendingIndexMessagesSpaced is DrainPendingIndexMessages with a publish spacing: a row is
// claimed only when no row for its resource was published within spacing (zero for none), so a
// resource's deliveries are at least spacing apart across every pod (see drainClaimQuery).
func (r *OutboxRepo) DrainPendingIndexMessagesSpaced(
	ctx context.Context,
	limit int,
	lease, spacing time.Duration,
	deliver func(context.Context, *model.OutboxMessage) error,
) (published, rejected int, err error) {
	if limit <= 0 {
		limit = defaultOutboxBatch
	}
	// PHASE 1 — claim. A SHORT transaction: stamp the lease, commit, release the connection.
	claimed, err := r.claimBatch(ctx, limit, claimLease(lease), spacing, nil)
	if err != nil {
		return 0, 0, err
	}
	published, rejected, _ = r.deliverClaimed(ctx, claimed, deliver)
	return published, rejected, nil
}

// DeliverIndexMessagesByID claims those of ids that are claimable now and delivers each through
// deliver, settling it exactly as DrainPendingIndexMessages does. An X-Sync request uses it to
// send the rows its own write queued.
//
// The claim is the relay's (see drainClaimQuery), narrowed to ids: a row behind an older pending
// row for the same resource, or leased by a peer, is not claimed, and the caller waits for it
// instead. That is what keeps a resource's updates in order whichever sender delivers them.
//
// A row still claimed when ctx ends is released unsent rather than left to its lease: nothing
// reached the indexer, and a held lease would hold back the resource's later rows for all of it.
//
// claimed is how many rows were claimed.
func (r *OutboxRepo) DeliverIndexMessagesByID(
	ctx context.Context,
	ids []int64,
	lease time.Duration,
	deliver func(context.Context, *model.OutboxMessage) error,
) (claimed int, err error) {
	if len(ids) == 0 {
		return 0, nil
	}
	rows, err := r.claimBatch(ctx, len(ids), claimLease(lease), 0, ids)
	if err != nil {
		return 0, err
	}
	_, _, reached := r.deliverClaimed(ctx, rows, deliver)
	for _, c := range rows[reached:] {
		if _, serr := r.settle(ctx, c, model.ErrIndexDeliveryNotSent); serr != nil {
			slog.WarnContext(ctx, "failed to release an unsent index message (its lease expires on its own)",
				"message_id", c.msg.ID, "error", serr)
		}
	}
	return len(rows), nil
}

// deliverClaimed delivers claimed rows in order and settles each one. reached is how many rows
// it got to before ctx ended; the rest are still claimed.
func (r *OutboxRepo) deliverClaimed(
	ctx context.Context,
	claimed []claimedRow,
	deliver func(context.Context, *model.OutboxMessage) error,
) (published, rejected, reached int) {
	// PHASE 2 — publish, with NO transaction and NO pool connection held.
	//
	// deliver is a NATS request/reply that waits on the indexer, and the pass budget allows up to
	// relayPassTimeout (30s; with request/reply on, one wait plus 70s) across a batch. Doing this inside the claim transaction pinned a
	// pool connection for that whole time: with a small pool a slow indexer blocked every
	// brief/campaign write and the readiness probe, converting the broker degradation this table
	// exists to ISOLATE into a service outage. It also defeated the bounded Relay.Stop, because
	// the pool.Close() that follows waits on a checked-out connection.
	for _, c := range claimed {
		// Stop early on shutdown rather than pushing through a cancelled context. Unretired rows
		// keep their lease, which expires on its own, so the next process picks them up.
		if ctx.Err() != nil {
			break
		}
		reached++
		derr := deliver(ctx, c.msg)

		// PHASE 3 — retire, in its own short transaction, guarded on still holding the lease.
		// Uses a context detached from ctx: on shutdown the publish above may have SUCCEEDED,
		// and a cancelled ctx would skip the retire and republish a delivered message next pass.
		//
		// Continue on a settle error rather than returning: a transient DB hiccup should not
		// abandon the rest of the claimed batch. The failed row stays claimed with a live lease
		// but will be retried next pass after the lease expires. Log it so it does not go
		// unseen, but move to the next row rather than stalling the whole batch.
		failed, rerr := r.settle(ctx, c, derr)
		if rerr != nil {
			slog.WarnContext(ctx, "failed to settle index message (row will retry on next pass)",
				"message_id", c.msg.ID, "error", rerr)
			continue
		}
		switch {
		case derr == nil:
			published++
		case failed:
			rejected++
		}
	}
	return published, rejected, reached
}

// claimedRow pairs a claimed message with the lease token that authorises retiring it.
type claimedRow struct {
	msg   *model.OutboxMessage
	owner string
}

// claimBatch runs the claim in one short transaction and commits before returning, so no pool
// connection is held across the publish that follows. A nil ids claims from the whole table.
func (r *OutboxRepo) claimBatch(ctx context.Context, limit int, lease, spacing time.Duration, ids []int64) ([]claimedRow, error) {
	// Retire stuck heads first, so the row that replaces them is claimable in this same claim.
	// Its own short transaction: a failure here is logged and the claim goes ahead exactly as it
	// did before supersession existed, rather than stopping every delivery.
	//
	// The relay's claim only (ids == nil). An X-Sync wait claims once per row on every 200ms poll,
	// and running the table-wide supersede there would multiply it by every in-flight request; a
	// row an X-Sync request waits on behind a stuck head is unblocked by the relay's next pass.
	if ids == nil {
		if serr := r.supersedeStuck(ctx); serr != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "could not supersede stuck index messages (the claim goes ahead)", "error", serr)
		}
	}

	owner := leaseOwner()
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("drain index outbox: begin claim tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// See drainClaimQuery for the properties this claim holds at once: exclusivity via the
	// lease, per-resource ordering, and backoff so a poison row cannot starve the batch.
	var spacingArg *string
	if spacing > 0 {
		s := spacing.String()
		spacingArg = &s
	}
	rows, qerr := tx.Query(ctx, drainClaimQuery, limit, lease.String(), owner, ids, spacingArg)
	if qerr != nil {
		return nil, fmt.Errorf("claim pending index messages: %w", qerr)
	}
	var claimed []claimedRow
	for rows.Next() {
		var (
			m     model.OutboxMessage
			raw   []byte
			until time.Time
		)
		if serr := rows.Scan(&m.ID, &m.ObjectType, &m.ObjectID, &raw, &m.Attempts, &m.SyncRequested, &until); serr != nil {
			rows.Close()
			return nil, fmt.Errorf("scan pending index message: %w", serr)
		}
		m.Payload = json.RawMessage(raw)
		claimed = append(claimed, claimedRow{msg: &m, owner: owner})
	}
	rows.Close()
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("iterate pending index messages: %w", rerr)
	}
	if cerr := tx.Commit(ctx); cerr != nil {
		// Nothing was leased, so the rows stay claimable. Returning empty is correct.
		return nil, fmt.Errorf("drain index outbox: commit claim: %w", cerr)
	}
	return claimed, nil
}

// settle records the outcome of one publish in its own short transaction.
//
// The context is DETACHED from the pass context (keeping only its values) and given its own
// small budget. On shutdown the publish may have already succeeded, and settling under a
// cancelled context would leave a delivered message pending — republished next pass. That is
// safe but wasteful, and for a failure it would lose the attempt stamp that drives the backoff,
// letting a poison row spin at full rate.
//
// failed reports whether this settle moved the row to failed; a rejection settled after the
// lease passed to a peer moves nothing.
func (r *OutboxRepo) settle(ctx context.Context, c claimedRow, deliverErr error) (failed bool, err error) {
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()

	// retried reports whether this settle recorded a plain failure: the row stays pending and is
	// retried after its backoff.
	var retried bool

	tx, err := r.db.Begin(settleCtx)
	if err != nil {
		return false, fmt.Errorf("settle index message %d: begin tx: %w", c.msg.ID, err)
	}
	defer func() { _ = tx.Rollback(settleCtx) }()

	switch {
	case deliverErr == nil:
		// A false here means the lease expired mid-publish and another pod owns the row now.
		// Not an error: that pod republishes, and the indexer overwrites by object id.
		if _, merr := markPublishedTx(settleCtx, tx, c.msg.ID, c.owner); merr != nil {
			return false, fmt.Errorf("mark index message %d published: %w", c.msg.ID, merr)
		}
	case errors.Is(deliverErr, model.ErrIndexMessageRejected):
		var ferr error
		if failed, ferr = markFailedTx(settleCtx, tx, c.msg.ID, deliverErr.Error(), c.owner); ferr != nil {
			return false, fmt.Errorf("mark index message %d failed: %w", c.msg.ID, ferr)
		}
	case errors.Is(deliverErr, model.ErrIndexDeliveryAbandoned):
		if aerr := recordAbandonedTx(settleCtx, tx, c.msg.ID, deliverErr.Error(), c.owner); aerr != nil {
			return false, fmt.Errorf("record index message %d abandoned: %w", c.msg.ID, aerr)
		}
	case errors.Is(deliverErr, model.ErrIndexDeliveryNotSent):
		if _, rerr := tx.Exec(settleCtx, releaseUnsentSQL, c.msg.ID, c.owner); rerr != nil {
			return false, fmt.Errorf("release unsent index message %d: %w", c.msg.ID, rerr)
		}
	default:
		var rerr error
		if retried, rerr = recordFailureTx(settleCtx, tx, c.msg.ID, deliverErr.Error(), c.owner); rerr != nil {
			return false, fmt.Errorf("record index message %d failure: %w", c.msg.ID, rerr)
		}
	}
	if cerr := tx.Commit(settleCtx); cerr != nil {
		// A genuinely published message stays PENDING and republishes next pass. Safe: the
		// indexer overwrites by object id, so a duplicate is a no-op.
		return false, fmt.Errorf("settle index message %d: commit: %w", c.msg.ID, cerr)
	}
	if retried {
		logDeliveryFailure(ctx, c.msg, deliverErr)
	}
	if failed {
		// The one signal for a failed row: there is no metric, so alerting keys on this line.
		// Logged after the commit, and only when this pod's write moved the row, so a row is
		// reported once.
		slog.ErrorContext(ctx, "index message rejected by the indexer; moved to failed (fix the cause, then run cmd/reindex for the resource; never clear failed_at)",
			"message_id", c.msg.ID, "object_type", c.msg.ObjectType, "object_id", c.msg.ObjectID,
			"error", truncateErr(deliverErr.Error()))
	}
	return failed, nil
}

// markPublishedSQL retires a row, but ONLY while this pod still holds the lease it claimed.
//
// The lease can expire mid-publish (a long broker stall), at which point another pod may claim
// and publish the same row. Retiring unconditionally would then let this pod's late write race
// the peer's. The leased_by/leased_until guard makes the retire a no-op in that case: the row
// stays owned by whoever holds the live lease. The message may be delivered twice, which is
// safe — the indexer overwrites by object id — but it is never retired by a pod that no longer
// owns it.
//
// published_at uses clock_timestamp(), not now(): now() would stamp TRANSACTION-START time, and
// this runs in its own short transaction after a publish that may have taken seconds.
const markPublishedSQL = `UPDATE index_outbox
	SET published_at = clock_timestamp(), leased_until = NULL, leased_by = NULL
	WHERE id = $1
	  AND published_at IS NULL
	  AND leased_by = $2
	  AND leased_until > clock_timestamp()`

func markPublishedTx(ctx context.Context, tx pgx.Tx, id int64, leaseOwner string) (bool, error) {
	tag, err := tx.Exec(ctx, markPublishedSQL, id, leaseOwner)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// recordFailureSQL advances the attempt count and STAMPS the attempt time. The stamp is what
// makes the backoff in drainClaimQuery work: without it a permanently failing row keeps a NULL
// last_attempt_at, stays eligible on every pass, and starves the batch.
//
// It also RELEASES the lease. A failed row must become claimable again as soon as its backoff
// elapses; leaving the lease set would block it (and, via the predecessor rule, its whole
// resource) until the lease expired on its own, stacking an arbitrary lease wait on top of the
// backoff the row already serves.
//
// Guarded on leased_by like the retire: a pod whose lease already expired must not stamp an
// attempt onto a row another pod now owns, or it would corrupt that pod's backoff accounting.
const recordFailureSQL = `UPDATE index_outbox
	SET attempts = attempts + 1,
	    last_error = $2,
	    last_attempt_at = clock_timestamp(),
	    leased_until = NULL,
	    leased_by = NULL
	WHERE id = $1
	  AND published_at IS NULL
	  AND leased_by = $3
	  AND leased_until > clock_timestamp()`

func recordFailureTx(ctx context.Context, tx pgx.Tx, id int64, cause, leaseOwner string) (bool, error) {
	tag, err := tx.Exec(ctx,
		recordFailureSQL,
		id, truncateErr(cause), leaseOwner)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// logDeliveryFailure reports a delivery that failed without a verdict from the indexer (no
// reply in time, no responder, a transient error, a stamp that could not be built). The row
// stays pending and is retried after its backoff. Before #776 this branch logged nothing, so a
// row retried hourly for days left no trace in this service's logs. attempts is the count after
// this failure. ack_timeout separates "the indexer may have applied it but did not answer in
// time" (model.ErrIndexAckTimeout) from every other failure, so the two can be alerted on apart.
func logDeliveryFailure(ctx context.Context, msg *model.OutboxMessage, deliverErr error) {
	slog.WarnContext(ctx, "index message delivery failed; it stays pending and retries after a backoff",
		"message_id", msg.ID, "object_type", msg.ObjectType, "object_id", msg.ObjectID,
		"attempts", msg.Attempts+1, "ack_timeout", errors.Is(deliverErr, model.ErrIndexAckTimeout),
		"error", truncateErr(deliverErr.Error()))
}

// recordAbandonedSQL records a request this pod stopped waiting for (a shutdown cancelled it)
// and, unlike recordFailureSQL, KEEPS the lease. The indexer may still apply the request: a
// peer that resent it, or sent the resource's next row, could land before it. The lease the
// relay claimed with ends at least one request wait plus a margin after the request started,
// and the wait outlasts the indexer's own timeout, so by expiry the indexer has given up.
//
// Guarded on the lease like the other settle writes, for the same reason.
const recordAbandonedSQL = `UPDATE index_outbox
	SET attempts = attempts + 1,
	    last_error = $2,
	    last_attempt_at = clock_timestamp()
	WHERE id = $1
	  AND published_at IS NULL
	  AND leased_by = $3
	  AND leased_until > clock_timestamp()`

func recordAbandonedTx(ctx context.Context, tx pgx.Tx, id int64, cause, leaseOwner string) error {
	_, err := tx.Exec(ctx, recordAbandonedSQL, id, truncateErr(cause), leaseOwner)
	return err
}

// releaseUnsentSQL hands back a claimed row that was never sent. Unlike recordFailureSQL it
// counts no attempt and stamps no attempt time, so the row serves no backoff: nothing reached the
// indexer, and the row is claimable again at once.
//
// Guarded on the lease like the other settle writes, for the same reason.
const releaseUnsentSQL = `UPDATE index_outbox
	SET leased_until = NULL,
	    leased_by = NULL
	WHERE id = $1
	  AND published_at IS NULL
	  AND leased_by = $2
	  AND leased_until > clock_timestamp()`

// markFailedSQL moves a row the indexer REJECTED to failed. The claim and the predecessor check
// both skip failed rows (see drainClaimQuery), so it is never sent again and no longer holds back
// its resource's later rows. published_at stays NULL, so the prune keeps the row for inspection.
//
// Guarded on the lease like the other settle writes, for the same reason.
const markFailedSQL = `UPDATE index_outbox
	SET failed_at = clock_timestamp(),
	    attempts = attempts + 1,
	    last_error = $2,
	    last_attempt_at = clock_timestamp(),
	    leased_until = NULL,
	    leased_by = NULL
	WHERE id = $1
	  AND published_at IS NULL
	  AND leased_by = $3
	  AND leased_until > clock_timestamp()`

func markFailedTx(ctx context.Context, tx pgx.Tx, id int64, cause, leaseOwner string) (bool, error) {
	tag, err := tx.Exec(ctx, markFailedSQL, id, truncateErr(cause), leaseOwner)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// maxOutboxErrLen bounds what a dependency's error text can write into the row.
const maxOutboxErrLen = 500

func truncateErr(s string) string {
	r := []rune(s)
	if len(r) <= maxOutboxErrLen {
		return s
	}
	return string(r[:maxOutboxErrLen])
}

// outboxRetention is how long a PUBLISHED row is kept before pruning.
//
// Long enough to be useful for an incident post-mortem ("was this brief indexed, and with what
// payload?"), short enough that the table cannot grow without bound. Only published rows are
// eligible — a pending row is undelivered work and is never pruned, however old.
const outboxRetention = 7 * 24 * time.Hour

// prunePassLimit bounds one delete so a first prune over a large backlog cannot hold a long
// transaction or spike replication lag. The relay prunes every pass, so a backlog drains over
// several passes rather than in one statement.
const prunePassLimit = 5000

// pruneQuery deletes DELIVERED history only.
//
// PENDING rows are never pruned, at any age. They are undelivered work, and this service has no
// full-reindex path — so discarding one is UNRECOVERABLE. The cases that matter are exactly the
// ones with no later write to repair them: a terminal brief archive (the brief stays searchable
// forever) and a created-then-never-edited campaign. An age-based sweep cannot tell "the
// indexer has been down for a month" from "this message is obsolete", and guessing wrong loses
// data permanently. Unbounded growth from a deliberately disabled indexer is handled at the
// SOURCE instead (see Container.newIndexPayload) rather than by deleting undelivered work.
//
// SUPERSEDED rows are delivered history too: the row that replaced them carries their content.
// They are pruned on the same window, through their own partial index (migration 000065).
const pruneQuery = `DELETE FROM index_outbox WHERE id IN (
	(SELECT id FROM index_outbox
	 WHERE published_at IS NOT NULL AND published_at < now() - $1::interval
	 ORDER BY id
	 LIMIT $2)
	UNION ALL
	(SELECT id FROM index_outbox
	 WHERE superseded_at IS NOT NULL AND superseded_at < now() - $1::interval
	 ORDER BY id
	 LIMIT $2)
)`

// PrunePublishedIndexMessages deletes PUBLISHED rows older than outboxRetention. Pending rows
// are never eligible — see pruneQuery.
//
// Without this the table grows with EVERY brief and campaign mutation and never shrinks: each
// row carries a full JSONB payload, so the table, its backups, and the vacuum workload all grow
// unbounded until storage runs out. The partial index stays small either way (it only covers
// pending rows), which is exactly why the growth would go unnoticed until it was a problem.
//
// Deleting by id via a bounded subquery keeps the statement short. The partial index added in
// migration 000012 (published_at, WHERE published_at IS NOT NULL) gives the inner SELECT a
// direct path to prunable rows — without it, a large mostly-PENDING backlog would force an
// id-ordered scan past every pending row before the LIMIT is satisfied, on every ~15s pass.
func (r *OutboxRepo) PrunePublishedIndexMessages(ctx context.Context, olderThan time.Duration, limit int) (int64, error) {
	if olderThan <= 0 {
		olderThan = outboxRetention
	}
	if limit <= 0 {
		limit = prunePassLimit
	}
	tag, err := r.db.Exec(ctx, pruneQuery, olderThan.String(), limit)
	if err != nil {
		return 0, fmt.Errorf("prune published index messages: %w", err)
	}
	return tag.RowsAffected(), nil
}

// stalePendingQuery lists pending rows queued more than $1 ago, oldest first. Failed and
// superseded rows are settled, so they are not stale. It reads limit+1 rows so the caller can
// tell "exactly limit" from "at least limit".
const stalePendingQuery = `SELECT id, object_type, object_id, attempts, COALESCE(last_error, ''), created_at, last_attempt_at
	FROM index_outbox
	WHERE published_at IS NULL
	  AND failed_at IS NULL
	  AND superseded_at IS NULL
	  AND created_at < now() - $1::interval
	ORDER BY id
	LIMIT $2`

// DefaultStaleIndexMessageLimit bounds one stale-row scan.
const DefaultStaleIndexMessageLimit = 100

// StalePendingIndexMessages returns up to limit+1 pending rows queued more than olderThan ago
// (limit <= 0 uses DefaultStaleIndexMessageLimit). More than limit rows means the true count is
// larger. Read-only: it reports, the relay and supersedeQuery repair.
func (r *OutboxRepo) StalePendingIndexMessages(ctx context.Context, olderThan time.Duration, limit int) ([]model.StaleOutboxMessage, error) {
	if limit <= 0 {
		limit = DefaultStaleIndexMessageLimit
	}
	rows, err := r.db.Query(ctx, stalePendingQuery, olderThan.String(), limit+1)
	if err != nil {
		return nil, fmt.Errorf("scan stale index messages: %w", err)
	}
	defer rows.Close()
	var out []model.StaleOutboxMessage
	for rows.Next() {
		var m model.StaleOutboxMessage
		if serr := rows.Scan(&m.ID, &m.ObjectType, &m.ObjectID, &m.Attempts, &m.LastError, &m.CreatedAt, &m.LastAttemptAt); serr != nil {
			return nil, fmt.Errorf("scan stale index message: %w", serr)
		}
		out = append(out, m)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("iterate stale index messages: %w", rerr)
	}
	return out, nil
}

// indexMessageStatesSQL reads where rows stand. Pending is the default, so a row that is neither
// published nor failed needs no third state column.
//
// A SUPERSEDED row stands where the row that replaced it stands: that row carries its content,
// so an X-Sync request waiting on the older row is answered when the newer one is published or
// failed. The lookup follows the actual superseded_by links (chain), so a row of the same
// resource that is not on the chain (one that committed late and failed, say) never answers for
// it. A hop to a row that is gone ends at a pruned row, which was published, since the prune
// removes only published and superseded rows and a superseded row's link is followed first. A
// chain longer than maxSupersedeHops, or a superseded row with no link, reads as pending.
const indexMessageStatesSQL = `WITH RECURSIVE chain AS (
	SELECT o.id AS start_id, o.id AS cur, 0 AS depth
	FROM index_outbox o
	WHERE o.id = ANY($1::bigint[])
	UNION ALL
	SELECT c.start_id, n.superseded_by, c.depth + 1
	FROM chain c
	JOIN index_outbox n ON n.id = c.cur
	WHERE n.superseded_at IS NOT NULL
	  AND n.superseded_by IS NOT NULL
	  AND c.depth < ` + maxSupersedeHopsSQL + `
),
last AS (
	SELECT DISTINCT ON (start_id) start_id, cur
	FROM chain
	ORDER BY start_id, depth DESC
)
SELECT l.start_id,
	CASE WHEN r.id IS NULL THEN true ELSE r.superseded_at IS NULL AND r.published_at IS NOT NULL END,
	CASE WHEN r.id IS NULL THEN false ELSE r.superseded_at IS NULL AND r.failed_at IS NOT NULL END
FROM last l
LEFT JOIN index_outbox r ON r.id = l.cur`

// maxSupersedeHopsSQL bounds the superseded_by chain indexMessageStatesSQL follows. Each hop is a
// supersession of a stuck resource, so a real chain is a handful of hops.
const maxSupersedeHopsSQL = "32"

// IndexMessageStates reports where each of ids stands. An id with no row is absent from the
// result: within an X-Sync wait that means its transaction rolled back, because published rows
// are pruned only after outboxRetention.
func (r *OutboxRepo) IndexMessageStates(ctx context.Context, ids []int64) (map[int64]model.OutboxRowState, error) {
	states := make(map[int64]model.OutboxRowState, len(ids))
	if len(ids) == 0 {
		return states, nil
	}
	rows, err := r.db.Query(ctx, indexMessageStatesSQL, ids)
	if err != nil {
		return nil, fmt.Errorf("read index message states: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id                int64
			published, failed bool
		)
		if serr := rows.Scan(&id, &published, &failed); serr != nil {
			return nil, fmt.Errorf("scan index message state: %w", serr)
		}
		switch {
		case published:
			states[id] = model.OutboxRowPublished
		case failed:
			states[id] = model.OutboxRowFailed
		default:
			states[id] = model.OutboxRowPending
		}
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("iterate index message states: %w", rerr)
	}
	return states, nil
}

const (
	enqueueIndexMessageSQL     = `INSERT INTO index_outbox (object_type, object_id, payload) VALUES ($1,$2,$3)`
	enqueueSyncIndexMessageSQL = `INSERT INTO index_outbox (object_type, object_id, payload, sync_requested) VALUES ($1,$2,$3,true) RETURNING id`
)

// enqueueIndexMessage writes an outbox row inside an EXISTING transaction. Unexported and
// tx-scoped by signature: an outbox row that does not co-commit with its resource provides none
// of the guarantee the table exists for.
//
// When ctx carries a domain.IndexWait (an X-Sync request), the row is marked sync_requested and
// its id is recorded so the request can wait for it after the commit.
func enqueueIndexMessage(ctx context.Context, tx pgx.Tx, objectType, objectID string, payload []byte) error {
	wait := domain.IndexWaitFrom(ctx)
	if wait == nil {
		if _, err := tx.Exec(ctx, enqueueIndexMessageSQL, objectType, objectID, payload); err != nil {
			return fmt.Errorf("enqueue index message for %s %s: %w", objectType, objectID, err)
		}
		return nil
	}
	var id int64
	if err := tx.QueryRow(ctx, enqueueSyncIndexMessageSQL, objectType, objectID, payload).Scan(&id); err != nil {
		return fmt.Errorf("enqueue index message for %s %s: %w", objectType, objectID, err)
	}
	wait.Add(id)
	return nil
}
