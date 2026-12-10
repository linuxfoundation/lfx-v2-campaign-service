// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package postgres

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// xStatsJobLedgerClass is the first key of the two-int transaction advisory lock a Reserve holds:
// "XSJB". The class keeps it apart from every other two-int lock in this package — the Reddit
// report ledger ("RRPT"), the keyword-targeting lock ("RKTW"), the campaign slot lock
// (campaignSlotLockNamespace) and the archived-asset prune ("CAPR") — and the two-int form is a
// separate key space from the one-bigint form. ("XSTJ", the retired X stats-job lease's class, is
// deliberately not reused: during a rolling deploy an N-1 pod may still hold it.)
const xStatsJobLedgerClass int32 = 0x58534A42

// xStatsJobLedgerTimeout bounds one ledger call: for Reserve, every lock attempt, the statements
// and the commit. A Reserve holds the lock for one short statement, so a wait this long means the
// database is not answering — and the read is refused (fail closed) rather than left to the
// request's own, longer, deadline.
const xStatsJobLedgerTimeout = 5 * time.Second

// xStatsJobLedgerPruneLimit bounds the expired rows one Reserve deletes, so a backlog is cleared
// over several Reserves instead of inside one.
const xStatsJobLedgerPruneLimit = 500

// xStatsJobLedgerLockBusyWait is how long a Reserve that found the account's lock held waits
// (plus jitter) before asking again: the holder runs one short statement.
const xStatsJobLedgerLockBusyWait = 20 * time.Millisecond

const (
	xStatsJobLedgerLockSQL = "SELECT pg_try_advisory_xact_lock($1, $2)"

	// xStatsJobLedgerReserveSQL counts the account's unexpired slots and inserts $2 more when they
	// fit within $3, in ONE statement on ONE clock reading (t, MATERIALIZED). It runs after the lock
	// statement, so its snapshot — taken at statement start under READ COMMITTED — sees every slot
	// a previous holder committed. It returns the new slots' ids (NULL when full) and the count
	// before the insert.
	//
	// The prune deletes expired rows of ANY account, skipping rows another Reserve is deleting
	// (SKIP LOCKED). An expired row is outside every count, so deleting it — or not — changes no
	// answer; the count filters by expiry itself (a data-modifying CTE's effect is not visible to
	// the rest of the statement).
	//
	// $1 account, $2 jobs, $3 limit, $4 hold seconds, $5 prune limit.
	xStatsJobLedgerReserveSQL = `
WITH t AS MATERIALIZED (SELECT clock_timestamp() AS now),
pruned AS (
    DELETE FROM x_stats_job_slots
    WHERE id IN (
        SELECT s.id FROM x_stats_job_slots s, t
        WHERE s.expires_at <= t.now
        LIMIT $5
        FOR UPDATE OF s SKIP LOCKED
    )
),
w AS (
    SELECT count(*) AS n
    FROM x_stats_job_slots s, t
    WHERE s.ad_account_id = $1 AND s.expires_at > t.now
),
ins AS (
    INSERT INTO x_stats_job_slots (ad_account_id, expires_at)
    SELECT $1, t.now + make_interval(secs => $4)
    FROM t, w, generate_series(1, $2::int)
    WHERE w.n + $2::int <= $3::int
    RETURNING id
)
SELECT (SELECT array_agg(id ORDER BY id) FROM ins), (SELECT n FROM w)::int`

	// xStatsJobLedgerSettleSQL replaces a reservation's slots with one per job left running, in
	// one statement (so one transaction: no reader sees the account between the delete and the
	// insert). It needs no lock: it can only raise the count past the limit when the read left
	// more jobs than it reserved, and those jobs exist on X whatever the ledger says.
	//
	// $1 account, $2 reserved slot ids, $3 job ids, $4 unknown jobs, $5 hold seconds.
	xStatsJobLedgerSettleSQL = `
WITH d AS (
    DELETE FROM x_stats_job_slots WHERE ad_account_id = $1 AND id = ANY($2::bigint[])
)
INSERT INTO x_stats_job_slots (ad_account_id, job_id, expires_at)
SELECT $1, k.job_id, clock_timestamp() + make_interval(secs => $5)
FROM (
    SELECT unnest($3::text[]) AS job_id
    UNION ALL
    SELECT NULL FROM generate_series(1, $4::int)
) k`

	xStatsJobLedgerAbandonedSQL = `
SELECT job_id FROM x_stats_job_slots
WHERE ad_account_id = $1 AND job_id IS NOT NULL AND expires_at > clock_timestamp()
ORDER BY expires_at, id
LIMIT $2`

	xStatsJobLedgerFinishedSQL = "DELETE FROM x_stats_job_slots WHERE ad_account_id = $1 AND job_id = ANY($2::text[])"
)

// XStatsJobLedger implements domain.XStatsJobLedger on the x_stats_job_slots table (migration
// 000064): one row per X stats job that may be running, so every replica counts every replica's
// jobs and the audience read's outstanding-job budget is account-wide. It replaces the per-account
// session lease that let only one pod create stats jobs and made every other pod answer 503.
//
// ATOMIC PER ACCOUNT. A Reserve is one transaction: pg_try_advisory_xact_lock on the account's
// key, then one statement that counts and inserts. Two Reserves on one account — on any replicas
// — therefore run one after the other, and the second counts the first's slots; without the lock
// two concurrent counts could both see room for one more read and both insert. The lock is the
// TRANSACTION form, released by the commit, so it can never be stranded on a pooled connection;
// it is held for one short statement, never across an X call.
//
// TRY, NEVER BLOCK — the keyword-targeting lock's and Reddit ledger's rule. A Reserve that finds
// the lock held commits its empty transaction at once (the connection goes back to the pool),
// waits xStatsJobLedgerLockBusyWait plus jitter, and asks again, all inside
// xStatsJobLedgerTimeout.
//
// THE DATABASE'S CLOCK. Expiry is stamped and compared with clock_timestamp() — never a pod's
// clock, which can skew between replicas, and never now(), the transaction's start.
//
// REDACTED ERRORS. Every error goes through newSafeDSNError against the pool's own DSN: a checkout
// that reconnects during an outage fails with pgconn text naming the configured user, host and
// database, and the dispatcher logs these errors. Identity (errors.Is/As) is kept.
//
// FAILS CLOSED. Every error — no pool, a failed checkout, a failed statement, the timeout running
// out — is returned, and the dispatcher refuses the read (domain.ErrXStatsJobLedgerUnavailable):
// no stats job is created unbudgeted.
//
// KEYS, NOT ACCOUNTS. The lock key is a 32-bit FNV of the account id. Two accounts that collide
// share a lock, which only serializes their Reserves; the COUNT is always by account id.
type XStatsJobLedger struct {
	pool    *Pool
	timeout time.Duration
}

// NewXStatsJobLedger returns the ledger on pool.
func NewXStatsJobLedger(pool *Pool) *XStatsJobLedger {
	return &XStatsJobLedger{pool: pool, timeout: xStatsJobLedgerTimeout}
}

var _ domain.XStatsJobLedger = (*XStatsJobLedger)(nil)

// xStatsJobLedgerKey is the second lock key for accountID: FNV-1a over the id, folded to int32.
func xStatsJobLedgerKey(accountID string) int32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(accountID))
	return int32(h.Sum32()) //nolint:gosec // a hash folded to the lock's int4 key, overflow intended
}

// XStatsJobLedgerLockKeys returns the two advisory-lock keys a Reserve on accountID takes, for
// the live tests and for operators reading pg_locks.
func XStatsJobLedgerLockKeys(accountID string) (int32, int32) {
	return xStatsJobLedgerClass, xStatsJobLedgerKey(accountID)
}

var errNoXStatsJobLedgerPool = errors.New("x stats-job ledger: no database pool")

func (l *XStatsJobLedger) ready() error {
	if l == nil || l.pool == nil || l.pool.Pool == nil {
		return errNoXStatsJobLedgerPool
	}
	return nil
}

// safeErr renders err safe to log against the pool's configured DSN (see REDACTED ERRORS).
func (l *XStatsJobLedger) safeErr(err error) error {
	return newSafeDSNError(l.pool.Config().ConnString(), err)
}

// Reserve implements domain.XStatsJobLedger. See the type comment.
func (l *XStatsJobLedger) Reserve(ctx context.Context, accountID string, n, limit int, hold time.Duration) (domain.XStatsJobReservation, error) {
	if err := l.ready(); err != nil {
		return domain.XStatsJobReservation{}, err
	}
	if n <= 0 || limit <= 0 || hold <= 0 {
		return domain.XStatsJobReservation{}, fmt.Errorf("x stats-job ledger: invalid reservation (n %d, limit %d, hold %s)", n, limit, hold)
	}
	ctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	for {
		var (
			ids         []int64
			outstanding int
			locked      bool
		)
		err := pgx.BeginFunc(ctx, l.pool.Pool, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, xStatsJobLedgerLockSQL, xStatsJobLedgerClass, xStatsJobLedgerKey(accountID)).Scan(&locked); err != nil {
				return fmt.Errorf("lock: %w", err)
			}
			if !locked {
				return nil // held by another Reserve: commit the empty transaction and ask again
			}
			if err := tx.QueryRow(ctx, xStatsJobLedgerReserveSQL, accountID, n, limit, hold.Seconds(),
				xStatsJobLedgerPruneLimit).Scan(&ids, &outstanding); err != nil {
				return fmt.Errorf("reserve: %w", err)
			}
			return nil
		})
		if err != nil {
			return domain.XStatsJobReservation{}, fmt.Errorf("x stats-job ledger: %w", l.safeErr(err))
		}
		if locked {
			if len(ids) == 0 {
				return domain.XStatsJobReservation{Outstanding: outstanding}, nil
			}
			return domain.XStatsJobReservation{SlotIDs: ids, Taken: true, Outstanding: outstanding}, nil
		}
		wait := xStatsJobLedgerLockBusyWait + rand.N(xStatsJobLedgerLockBusyWait) //nolint:gosec // spreading retries, not a secret
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return domain.XStatsJobReservation{}, fmt.Errorf("x stats-job ledger: the account's lock stayed busy: %w", ctx.Err())
		}
	}
}

// Settle implements domain.XStatsJobLedger.
func (l *XStatsJobLedger) Settle(ctx context.Context, accountID string, slotIDs []int64, jobIDs []string, unknown int, hold time.Duration) error {
	if err := l.ready(); err != nil {
		return err
	}
	if unknown < 0 || ((len(jobIDs) > 0 || unknown > 0) && hold <= 0) {
		return fmt.Errorf("x stats-job ledger: invalid settle (unknown %d, hold %s)", unknown, hold)
	}
	if jobIDs == nil {
		jobIDs = []string{}
	}
	if slotIDs == nil {
		slotIDs = []int64{}
	}
	ctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	if _, err := l.pool.Exec(ctx, xStatsJobLedgerSettleSQL, accountID, slotIDs, jobIDs, unknown, hold.Seconds()); err != nil {
		return fmt.Errorf("x stats-job ledger: settle: %w", l.safeErr(err))
	}
	return nil
}

// Abandoned implements domain.XStatsJobLedger.
func (l *XStatsJobLedger) Abandoned(ctx context.Context, accountID string, limit int) ([]string, error) {
	if err := l.ready(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	rows, err := l.pool.Query(ctx, xStatsJobLedgerAbandonedSQL, accountID, limit)
	if err != nil {
		return nil, fmt.Errorf("x stats-job ledger: abandoned: %w", l.safeErr(err))
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("x stats-job ledger: abandoned: %w", l.safeErr(err))
	}
	return ids, nil
}

// Finished implements domain.XStatsJobLedger. Deleting rows only lowers a count, so it needs no
// lock.
func (l *XStatsJobLedger) Finished(ctx context.Context, accountID string, jobIDs []string) error {
	if err := l.ready(); err != nil {
		return err
	}
	if len(jobIDs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	if _, err := l.pool.Exec(ctx, xStatsJobLedgerFinishedSQL, accountID, jobIDs); err != nil {
		return fmt.Errorf("x stats-job ledger: finished: %w", l.safeErr(err))
	}
	return nil
}
