// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package indexer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// IndexWaitOutbox is the outbox access an X-Sync wait needs beyond the relay's: the relay's
// claim narrowed to a request's own rows, and a read of where those rows stand.
// postgres.OutboxRepo implements it.
type IndexWaitOutbox interface {
	// DeliverIndexMessagesByID claims those of ids that are claimable now, delivers each and
	// settles it as the relay does.
	DeliverIndexMessagesByID(ctx context.Context, ids []int64, lease time.Duration, deliver func(context.Context, *model.OutboxMessage) error) (claimed int, err error)
	// IndexMessageStates reports each row's state; an id with no row is absent.
	IndexMessageStates(ctx context.Context, ids []int64) (map[int64]model.OutboxRowState, error)
}

// syncPollInterval is how often a wait re-reads rows it could not claim: a row behind an older
// row for the same resource, or leased by a peer, becomes claimable or settles while it waits.
const syncPollInterval = 200 * time.Millisecond

// syncMinSend is the least wait worth starting a request with. A row is claimed only when at
// least this much is left, and sent only when this much is still left after its stamp, whose
// project lookup is bounded by the resolver rather than by the wait. A row given up between the
// two is released unsent (model.ErrIndexDeliveryNotSent), with no attempt or backoff charged.
const syncMinSend = 250 * time.Millisecond

// syncStateReadTimeout bounds one read of a wait's rows. The read is detached from the request,
// so the last poll still answers when the wait ends mid-read; without a bound, a stuck pool would
// hold the handler past the wait and the shutdown drain.
const syncStateReadTimeout = time.Second

// WithSyncWait sets the total wait for an X-Sync request's rows. 0 means
// constants.DefaultIndexerSyncWait, and a longer wait than constants.MaxIndexerSyncWait is held
// to it.
func (r *Relay) WithSyncWait(d time.Duration) *Relay {
	r.syncWait = d
	return r
}

func (r *Relay) effectiveSyncWait() time.Duration {
	switch {
	case r.syncWait <= 0:
		return constants.DefaultIndexerSyncWait
	case r.syncWait > constants.MaxIndexerSyncWait:
		return constants.MaxIndexerSyncWait
	}
	return r.syncWait
}

// IndexWaitEnabled reports whether an X-Sync wait can be honoured. Without request/reply, a
// connected publisher or a service credential the relay sends nothing that will be replied to,
// so the request is answered as if it had not asked.
func (r *Relay) IndexWaitEnabled() (bool, string) {
	if _, ok := r.outbox.(IndexWaitOutbox); !ok {
		return false, "the outbox cannot deliver a request's own rows"
	}
	if r.requester() == nil {
		return false, "the indexer is not reached over request/reply (INDEXER_REQUEST_REPLY is off, or indexing is not connected)"
	}
	if strings.TrimSpace(r.authorization) == "" {
		return false, "no service credential (INDEXER_SERVICE_TOKEN) is configured, so the relay sends nothing"
	}
	return true, ""
}

// WaitForIndex sends the rows one X-Sync request queued and waits, at most the sync wait in
// total, for the indexer to confirm them.
//
// Each row is claimed with the relay's claim, so a row behind an older pending row for the same
// resource, or leased by a peer, is not sent here: it is polled until it becomes claimable, or
// until whoever holds it settles it. The waiter never sends a row it did not queue, so a
// resource's updates reach the indexer in order whichever sender delivers them.
//
// Published means every row is published, or has no row (its transaction rolled back).
// Rejected means at least one row is failed, by this waiter or a peer. Pending means the wait
// ended, or this waiter's own send got a reply other than OK or rejected; the row stays queued
// and the relay delivers it.
//
// The answer comes when the wait ends even if a step is still running. A step's stamp, settle
// and state read are detached from the request and bounded on their own (together about 11s),
// so waiting for them would hold a 30s wait past a caller's 30s timeout. The step finishes in
// the background and settles the row as it would have; a process that exits first leaves the
// row pending or leased, and the relay delivers it.
//
// When ctx carries the request's domain.IndexWait, the wait is also cut so the request answers
// within constants.MaxIndexerSyncWait of the write starting.
func (r *Relay) WaitForIndex(ctx context.Context, ids []int64) domain.IndexWaitResult {
	if len(ids) == 0 {
		return domain.IndexWaitResult{Outcome: domain.IndexWaitPublished}
	}
	if ok, reason := r.IndexWaitEnabled(); !ok {
		return domain.IndexWaitResult{Outcome: domain.IndexWaitPending, Reason: reason}
	}
	wait := r.effectiveSyncWait()
	if iw := domain.IndexWaitFrom(ctx); iw != nil {
		// The cap is the caller's whole timeout, and a write can spend seconds on an ad platform
		// before its rows are queued.
		wait = max(0, min(wait, r.syncBudget-time.Since(iw.Started())))
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	w := &syncWait{relay: r, outbox: r.outbox.(IndexWaitOutbox), rq: r.requester(), wait: wait}

	result := make(chan domain.IndexWaitResult, 1)
	go func() { result <- w.run(ctx, slices.Clone(ids)) }()
	select {
	case res := <-result:
		return res
	case <-ctx.Done():
		select {
		case res := <-result:
			return res
		default:
			return w.timedOut()
		}
	}
}

// run polls until the rows have an answer or the wait ends. Only its goroutine touches w's
// send results.
func (w *syncWait) run(ctx context.Context, remaining []int64) domain.IndexWaitResult {
	ticker := time.NewTicker(syncPollInterval)
	defer ticker.Stop()
	for {
		var res domain.IndexWaitResult
		var done bool
		if remaining, res, done = w.step(ctx, remaining); done {
			return res
		}
		// A step that ran past the wait leaves a tick pending as well, and select would pick
		// between the two at random, running more steps after the wait has ended.
		if ctx.Err() != nil {
			return w.timedOut()
		}
		select {
		case <-ctx.Done():
			return w.timedOut()
		case <-ticker.C:
		}
	}
}

// syncWait is the state of one WaitForIndex call.
type syncWait struct {
	relay  *Relay
	outbox IndexWaitOutbox
	rq     IndexRequester
	wait   time.Duration
	// sendErr is the first reply from this waiter's own sends that was neither OK, rejected nor
	// a wait that ran out: the indexer answered transient, or the send failed outright.
	sendErr error
	// rejectErr is the reply when this waiter's own send was rejected.
	rejectErr error
}

// step tries once to send each row still unsettled, then reads where every row stands. It
// returns the rows still pending, and done with the result once the wait has an answer.
func (w *syncWait) step(ctx context.Context, ids []int64) ([]int64, domain.IndexWaitResult, bool) {
	for _, id := range ids {
		if !w.hasTimeToSend(ctx) {
			break
		}
		if _, err := w.outbox.DeliverIndexMessagesByID(ctx, []int64{id}, w.relay.lease, w.deliver); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "X-Sync wait could not claim its index row; polling again", "message_id", id, "error", err)
		}
	}
	if w.sendErr != nil {
		slog.WarnContext(ctx, "X-Sync index request was not applied", "error", w.sendErr)
		return ids, w.pending(withReply("the search index did not apply the update", w.sendErr)), true
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), syncStateReadTimeout)
	states, err := w.outbox.IndexMessageStates(readCtx, ids)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "X-Sync wait could not read its index rows; polling again", "error", err)
		}
		return ids, domain.IndexWaitResult{}, false
	}
	var unsettled []int64
	for _, id := range ids {
		switch state, ok := states[id]; {
		case !ok, state == model.OutboxRowPublished:
		case state == model.OutboxRowFailed:
			return nil, w.rejected(), true
		default:
			unsettled = append(unsettled, id)
		}
	}
	if len(unsettled) == 0 {
		return nil, domain.IndexWaitResult{Outcome: domain.IndexWaitPublished}, true
	}
	return unsettled, domain.IndexWaitResult{}, false
}

func (w *syncWait) hasTimeToSend(ctx context.Context) bool {
	deadline, _ := ctx.Deadline()
	return ctx.Err() == nil && time.Until(deadline) >= syncMinSend
}

// deliver stamps and sends one claimed row with what is left of the wait.
//
// The send's context drops ctx's deadline but keeps its cancellation: the remaining wait is
// passed as the send's own wait, which the publisher refuses to start if the context's deadline
// is any shorter. A request that ends mid-send (the caller went away, or shutdown closed its
// connection, which happens well inside a 10s wait: the HTTP drain is about 2s) stops the send
// at once. That is reported as abandoned and keeps the row's lease, since the indexer may still
// apply it.
//
// The stamp is detached from the request: its project lookup is cached for the relay too, and a
// cancellation cached there would fail every row of the project for the cache's failure TTL.
// The resolver bounds each lookup itself.
func (w *syncWait) deliver(ctx context.Context, m *model.OutboxMessage) error {
	payload, err := w.relay.stamp(context.WithoutCancel(ctx), m.Payload)
	if err != nil {
		w.noteSendErr(err)
		return err
	}
	if !w.hasTimeToSend(ctx) {
		return model.ErrIndexDeliveryNotSent
	}
	deadline, _ := ctx.Deadline()
	sendCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	err = w.rq.SendIndexRequestWithin(sendCtx, m.ObjectType, m.ObjectID, payload, time.Until(deadline), true)
	w.noteSendErr(err)
	return err
}

func (w *syncWait) noteSendErr(err error) {
	switch {
	case err == nil, errors.Is(err, model.ErrIndexDeliveryAbandoned), errors.Is(err, model.ErrIndexDeliveryNotSent):
	case errors.Is(err, model.ErrIndexMessageRejected):
		if w.rejectErr == nil {
			w.rejectErr = err
		}
	case w.sendErr == nil:
		w.sendErr = err
	}
}

// withReply appends the indexer's own reply, from "ERROR: " on, when err carries one. The
// response body carries the result, so an error with no indexer reply (no responder, a failed
// stamp) adds nothing: its subject and wrapping stay in the log.
func withReply(reason string, err error) string {
	if err == nil {
		return reason
	}
	s := err.Error()
	i := strings.LastIndex(s, "ERROR: ")
	if i < 0 {
		return reason
	}
	return reason + ": " + truncateReply(s[i:])
}

func (w *syncWait) rejected() domain.IndexWaitResult {
	return domain.IndexWaitResult{Outcome: domain.IndexWaitRejected, Reason: withReply("the search index rejected the update", w.rejectErr)}
}

func (w *syncWait) timedOut() domain.IndexWaitResult {
	return w.pending(fmt.Sprintf("the search index did not confirm the update within %s", w.wait.Round(100*time.Millisecond)))
}

func (w *syncWait) pending(reason string) domain.IndexWaitResult {
	return domain.IndexWaitResult{Outcome: domain.IndexWaitPending, Reason: reason}
}
