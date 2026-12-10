// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package domain

import (
	"context"
	"errors"
	"time"
)

// ErrXStatsJobLedgerUnavailable indicates the shared X stats-job ledger could not be asked — none
// is bound, or the database failed or did not answer in time — so no stats job is created: the
// account-wide budget cannot be proven to have room, and creating jobs unbudgeted is what the
// ledger exists to prevent (fail closed). Transient: a retry may find the database back. The
// message is fixed, client-safe text: it reaches the HTTP body; the cause stays wrapped for the
// log.
var ErrXStatsJobLedgerUnavailable = errors.New("coordination of X stats jobs is unavailable; retry")

// XStatsJobReservation is the outcome of one XStatsJobLedger.Reserve. Taken reports the jobs were
// recorded, under SlotIDs (the handles Settle takes). Otherwise Outstanding is how many jobs the
// account already has outstanding, which left no room.
type XStatsJobReservation struct {
	SlotIDs     []int64
	Taken       bool
	Outstanding int
}

// XStatsJobLedger is the account-wide ledger of X stats jobs that may still be running, SHARED by
// every replica. X allows 100 concurrent stats jobs per ad ACCOUNT, and the account is shared by
// every foundation on the LF system account and by the X account monitor, so a budget each
// process keeps for itself lets N replicas spend N times it. With the ledger in Postgres any pod
// may create jobs and the account-wide total still holds — the design of the Reddit reporting
// ledger (RedditReportLedger, #380), applied to X's outstanding-job count rather than a sliding
// window. The Postgres implementation is postgres.XStatsJobLedger; the dispatcher's audience guard
// drives it (internal/dispatch/twitter_audience_guard.go).
//
// A slot is one job that may be running on X: reserved before the job is created, so a crash
// between the reserve and the create over-counts, never under-counts; and held until Settle
// resolves it or its hold passes on the ledger's own clock.
type XStatsJobLedger interface {
	// Reserve records n jobs for accountID, each held for hold, if the account's unexpired slots
	// plus n stay within limit — atomically with every other Reserve on the account from any
	// replica. A full budget is not an error: it is Taken false with Outstanding. An error means
	// the ledger could not be asked; the caller must then create no job (fail closed).
	Reserve(ctx context.Context, accountID string, n, limit int, hold time.Duration) (XStatsJobReservation, error)
	// Settle resolves a reservation once the read that took it has finished: the reserved slots
	// are removed, and one slot is recorded for each job the read left running on X — jobIDs by
	// id, and unknown more with no id (a create that may have committed with no usable id) — each
	// held for hold. A successful read settles with no jobs left. Not idempotent; an error leaves
	// the reserved slots held until they expire (over-counting, never under-counting).
	Settle(ctx context.Context, accountID string, slotIDs []int64, jobIDs []string, unknown int, hold time.Duration) error
	// Abandoned lists the ids of the account's unexpired jobs a read left running (at most
	// limit), so the caller can ask X which have finished. Slots with no id — a read in flight,
	// or an unknown job — are never listed: they only expire or settle.
	Abandoned(ctx context.Context, accountID string, limit int) ([]string, error)
	// Finished removes the account's slots for jobIDs, which X reports finished.
	Finished(ctx context.Context, accountID string, jobIDs []string) error
}
