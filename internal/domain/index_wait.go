// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package domain

import (
	"context"
	"slices"
	"sync"
	"time"
)

// IndexWait collects the outbox rows one X-Sync request writes, so the request can wait for the
// indexer to confirm them before it answers.
//
// It travels on the request context rather than through the repositories' signatures: every
// indexed write reaches the outbox through one helper, which reads it, so the eight repository
// methods that queue index updates need no change. An id from a transaction that later rolled
// back names no row; the waiter ignores it.
type IndexWait struct {
	started time.Time
	mu      sync.Mutex
	ids     []int64
}

type indexWaitKey struct{}

// WithIndexWait returns ctx carrying a new, empty IndexWait started now.
func WithIndexWait(ctx context.Context) (context.Context, *IndexWait) {
	w := &IndexWait{started: time.Now()}
	return context.WithValue(ctx, indexWaitKey{}, w), w
}

// Started is when the write began, which bounds how long its wait may run.
func (w *IndexWait) Started() time.Time { return w.started }

// IndexWaitFrom returns the IndexWait on ctx, or nil when the request did not ask to wait.
func IndexWaitFrom(ctx context.Context) *IndexWait {
	w, _ := ctx.Value(indexWaitKey{}).(*IndexWait)
	return w
}

// Add records one queued outbox row.
func (w *IndexWait) Add(id int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ids = append(w.ids, id)
}

// IDs returns the recorded rows in the order they were queued.
func (w *IndexWait) IDs() []int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.ids)
}

// IndexWaitOutcome is how an X-Sync wait ended.
type IndexWaitOutcome int

const (
	// IndexWaitPublished means the indexer replied OK for every row the write queued.
	IndexWaitPublished IndexWaitOutcome = iota
	// IndexWaitRejected means the indexer rejected at least one of them. The row is failed and
	// will not be retried.
	IndexWaitRejected
	// IndexWaitPending means at least one row was not confirmed in time, or got a transient
	// reply. It stays queued and is delivered later.
	IndexWaitPending
)

// IndexWaitResult is the end of one X-Sync wait. Reason is plain text for the response and log.
type IndexWaitResult struct {
	Outcome IndexWaitOutcome
	Reason  string
}

// IndexWaiter sends a request's own outbox rows and waits for the indexer's replies.
type IndexWaiter interface {
	// IndexWaitEnabled reports whether an X-Sync wait can be honoured, and why not when it
	// cannot: without request/reply, a publisher or a service token, no reply will ever come.
	IndexWaitEnabled() (enabled bool, reason string)
	// WaitForIndex delivers and waits for ids, bounded by the waiter's own wait.
	WaitForIndex(ctx context.Context, ids []int64) IndexWaitResult
}
