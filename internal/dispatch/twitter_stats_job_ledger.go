// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"sync"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// localXStatsJobLedger is a PROCESS-LOCAL domain.XStatsJobLedger: exact for one process only. The
// service never uses one — its X dispatcher's audience guard is bound to the Postgres ledger
// every replica shares (SetXStatsJobLedger) and refuses every stats job until it is. It exists for
// tests and for cmd/verify-metrics, whose database session is read-only and cannot write the
// shared ledger (NewLocalXStatsJobLedger).
type localXStatsJobLedger struct {
	now func() time.Time

	mu     sync.Mutex
	nextID int64
	// byAccount holds each account's unexpired slots; an account with none has no entry.
	byAccount map[string][]localXStatsJobSlot
}

type localXStatsJobSlot struct {
	id    int64
	jobID string
	until time.Time
}

// NewLocalXStatsJobLedger returns a process-local X stats-job ledger on the wall clock. Its jobs
// are NOT counted by the service's shared ledger, so a process using one (cmd/verify-metrics) can
// add up to one audience budget to an account the service is also reading — still far inside X's
// 100 concurrent jobs, but such a process is for off-peak operator use.
func NewLocalXStatsJobLedger() domain.XStatsJobLedger { return newLocalXStatsJobLedger(time.Now) }

func newLocalXStatsJobLedger(now func() time.Time) *localXStatsJobLedger {
	return &localXStatsJobLedger{now: now, byAccount: map[string][]localXStatsJobSlot{}}
}

var _ domain.XStatsJobLedger = (*localXStatsJobLedger)(nil)

// liveLocked prunes accountID's expired slots, dropping the entry when none is left, and returns
// the rest. l.mu must be held.
func (l *localXStatsJobLedger) liveLocked(accountID string, t time.Time) []localXStatsJobSlot {
	kept := l.byAccount[accountID][:0]
	for _, s := range l.byAccount[accountID] {
		if t.Before(s.until) {
			kept = append(kept, s)
		}
	}
	l.setLocked(accountID, kept)
	return kept
}

func (l *localXStatsJobLedger) setLocked(accountID string, slots []localXStatsJobSlot) {
	if len(slots) == 0 {
		delete(l.byAccount, accountID)
		return
	}
	l.byAccount[accountID] = slots
}

func (l *localXStatsJobLedger) Reserve(_ context.Context, accountID string, n, limit int, hold time.Duration) (domain.XStatsJobReservation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now()
	live := l.liveLocked(accountID, t)
	if len(live)+n > limit {
		return domain.XStatsJobReservation{Outstanding: len(live)}, nil
	}
	res := domain.XStatsJobReservation{Taken: true, Outstanding: len(live)}
	for range n {
		l.nextID++
		live = append(live, localXStatsJobSlot{id: l.nextID, until: t.Add(hold)})
		res.SlotIDs = append(res.SlotIDs, l.nextID)
	}
	l.setLocked(accountID, live)
	return res, nil
}

func (l *localXStatsJobLedger) Settle(_ context.Context, accountID string, slotIDs []int64, jobIDs []string, unknown int, hold time.Duration) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now()
	drop := make(map[int64]bool, len(slotIDs))
	for _, id := range slotIDs {
		drop[id] = true
	}
	live := l.liveLocked(accountID, t)
	kept := make([]localXStatsJobSlot, 0, len(live)+len(jobIDs)+unknown)
	for _, s := range live {
		if !drop[s.id] {
			kept = append(kept, s)
		}
	}
	add := func(jobID string) {
		l.nextID++
		kept = append(kept, localXStatsJobSlot{id: l.nextID, jobID: jobID, until: t.Add(hold)})
	}
	for _, id := range jobIDs {
		add(id)
	}
	for range unknown {
		add("")
	}
	l.setLocked(accountID, kept)
	return nil
}

func (l *localXStatsJobLedger) Abandoned(_ context.Context, accountID string, limit int) ([]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var ids []string
	for _, s := range l.liveLocked(accountID, l.now()) {
		if s.jobID != "" && len(ids) < limit {
			ids = append(ids, s.jobID)
		}
	}
	return ids, nil
}

func (l *localXStatsJobLedger) Finished(_ context.Context, accountID string, jobIDs []string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	done := make(map[string]bool, len(jobIDs))
	for _, id := range jobIDs {
		done[id] = true
	}
	live := l.liveLocked(accountID, l.now())
	kept := live[:0]
	for _, s := range live {
		if s.jobID == "" || !done[s.jobID] {
			kept = append(kept, s)
		}
	}
	l.setLocked(accountID, kept)
	return nil
}

// accounts reports how many accounts hold slots. Tests only.
func (l *localXStatsJobLedger) accounts() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.byAccount)
}
