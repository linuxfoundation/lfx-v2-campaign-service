// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package indexer

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// waitRow is one row of waitOutbox.
type waitRow struct {
	msg   *model.OutboxMessage
	state model.OutboxRowState
	// peerLeased blocks the claim, as a live lease held by another pod does.
	peerLeased bool
	// settledAs is the error class the last settle recorded.
	settledAs string
}

// waitOutbox models the claim by id: a row is claimable when pending, not leased by a peer, and
// not behind an older pending row for the same resource. Settle follows the real repo's split.
type waitOutbox struct {
	fakeOutbox
	mu   sync.Mutex
	rows []*waitRow
	// onPoll runs at each state read, so a test can change what a peer did between polls.
	onPoll func(o *waitOutbox)
	polls  int
}

func (o *waitOutbox) add(id int64, objectType, objectID string) *waitRow {
	m := outboxMsg(id, objectType)
	m.ObjectID = objectID
	m.SyncRequested = true
	r := &waitRow{msg: m}
	o.rows = append(o.rows, r)
	return r
}

func (o *waitOutbox) row(id int64) *waitRow {
	for _, r := range o.rows {
		if r.msg.ID == id {
			return r
		}
	}
	return nil
}

// requireSettledAs waits for row id to be settled as want: a step still running when the wait
// ends settles its row after WaitForIndex has answered.
func (o *waitOutbox) requireSettledAs(t *testing.T, id int64, want string) {
	t.Helper()
	require.Eventually(t, func() bool {
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.row(id).settledAs == want
	}, 3*time.Second, 10*time.Millisecond, "row %d is never settled as %s", id, want)
}

func (o *waitOutbox) claimable(r *waitRow) bool {
	if r.state != model.OutboxRowPending || r.peerLeased {
		return false
	}
	for _, older := range o.rows {
		if older.msg.ID < r.msg.ID && older.msg.ObjectType == r.msg.ObjectType && older.msg.ObjectID == r.msg.ObjectID && older.state == model.OutboxRowPending {
			return false
		}
	}
	return true
}

func (o *waitOutbox) DeliverIndexMessagesByID(ctx context.Context, ids []int64, _ time.Duration, deliver func(context.Context, *model.OutboxMessage) error) (int, error) {
	o.mu.Lock()
	var claimed []*waitRow
	for _, id := range ids {
		if r := o.row(id); r != nil && o.claimable(r) {
			r.peerLeased = true // our own lease, for the length of the delivery
			claimed = append(claimed, r)
		}
	}
	o.mu.Unlock()
	for _, r := range claimed {
		err := deliver(ctx, r.msg)
		o.mu.Lock()
		r.peerLeased = false
		switch {
		case err == nil:
			r.state, r.settledAs = model.OutboxRowPublished, "published"
		case errors.Is(err, model.ErrIndexMessageRejected):
			r.state, r.settledAs = model.OutboxRowFailed, "rejected"
		case errors.Is(err, model.ErrIndexDeliveryAbandoned):
			r.settledAs, r.peerLeased = "abandoned", true // the lease is kept
		case errors.Is(err, model.ErrIndexDeliveryNotSent):
			r.settledAs = "released"
		default:
			r.settledAs = "retry"
		}
		o.mu.Unlock()
	}
	return len(claimed), nil
}

func (o *waitOutbox) IndexMessageStates(_ context.Context, ids []int64) (map[int64]model.OutboxRowState, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.polls++
	if o.onPoll != nil {
		o.onPoll(o)
	}
	out := map[int64]model.OutboxRowState{}
	for _, id := range ids {
		if r := o.row(id); r != nil {
			out[id] = r.state
		}
	}
	return out, nil
}

// waitRelay builds a relay over out whose publisher talks to an in-process indexer answering
// reply on every request/reply subject.
func waitRelay(t *testing.T, out *waitOutbox, reply string, wait time.Duration) (*Relay, *received) {
	t.Helper()
	s := runNATS(t)
	got := respond(t, s, "lfx.indexer.index.>", reply)
	p := newTestPublisher(t, s, WithRequestReply(2*time.Second))
	return NewRelay(out, p, "Bearer service-token").WithSyncWait(wait), got
}

func TestWaitForIndex_SendsClaimableRowsWithSync(t *testing.T) {
	out := &waitOutbox{}
	out.add(1, ObjectTypeBrief, "b1")
	r, got := waitRelay(t, out, "OK", 2*time.Second)

	res := r.WaitForIndex(context.Background(), []int64{1})

	assert.Equal(t, domain.IndexWaitPublished, res.Outcome, res.Reason)
	require.Equal(t, 1, got.count())
	v, present := syncField(t, got.payloads[0])
	assert.True(t, present && v)
	assert.Equal(t, "published", out.row(1).settledAs)
}

func TestWaitForIndex_NoRowsOrNoIDsArePublishedWithoutSending(t *testing.T) {
	out := &waitOutbox{}
	r, got := waitRelay(t, out, "OK", 2*time.Second)

	assert.Equal(t, domain.IndexWaitPublished, r.WaitForIndex(context.Background(), nil).Outcome)
	assert.Equal(t, domain.IndexWaitPublished, r.WaitForIndex(context.Background(), []int64{42}).Outcome,
		"an id whose transaction rolled back names no row")
	assert.Zero(t, got.count())
}

// Two rows for one resource go out oldest first; the newer is claimable only once the older
// has settled, and the wait answers after both replies.
func TestWaitForIndex_SendsOneResourcesRowsInOrder(t *testing.T) {
	out := &waitOutbox{}
	out.add(1, ObjectTypeBrief, "b1")
	out.add(2, ObjectTypeBrief, "b1")
	r, got := waitRelay(t, out, "OK", 3*time.Second)

	res := r.WaitForIndex(context.Background(), []int64{1, 2})

	assert.Equal(t, domain.IndexWaitPublished, res.Outcome, res.Reason)
	require.Equal(t, 2, got.count())
	assert.Equal(t, "published", out.row(1).settledAs)
	assert.Equal(t, "published", out.row(2).settledAs)
}

// A row behind an older row it did not write is not sent until that row settles; the waiter
// polls, then claims it.
func TestWaitForIndex_PollsUntilThePredecessorSettles(t *testing.T) {
	out := &waitOutbox{}
	older := out.add(1, ObjectTypeBrief, "b1")
	older.peerLeased = true
	out.add(2, ObjectTypeBrief, "b1")
	out.onPoll = func(o *waitOutbox) {
		if o.polls == 3 {
			older.peerLeased, older.state = false, model.OutboxRowPublished
		}
	}
	r, got := waitRelay(t, out, "OK", 3*time.Second)

	start := time.Now()
	res := r.WaitForIndex(context.Background(), []int64{2})

	assert.Equal(t, domain.IndexWaitPublished, res.Outcome, res.Reason)
	assert.GreaterOrEqual(t, time.Since(start), 2*syncPollInterval, "it waited for the predecessor")
	assert.Equal(t, 1, got.count(), "only its own row is sent; the predecessor is never sent by the waiter")
}

func TestWaitForIndex_APeerPublishingTheRowIsPublished(t *testing.T) {
	out := &waitOutbox{}
	row := out.add(1, ObjectTypeBrief, "b1")
	row.peerLeased = true
	out.onPoll = func(o *waitOutbox) {
		if o.polls == 2 {
			row.state = model.OutboxRowPublished
		}
	}
	r, got := waitRelay(t, out, "OK", 3*time.Second)

	res := r.WaitForIndex(context.Background(), []int64{1})

	assert.Equal(t, domain.IndexWaitPublished, res.Outcome, res.Reason)
	assert.Zero(t, got.count())
}

func TestWaitForIndex_RejectedIsRejected(t *testing.T) {
	out := &waitOutbox{}
	out.add(1, ObjectTypeBrief, "b1")
	r, _ := waitRelay(t, out, "ERROR: rejected: index: missing object_id", 2*time.Second)

	res := r.WaitForIndex(context.Background(), []int64{1})

	assert.Equal(t, domain.IndexWaitRejected, res.Outcome)
	assert.Equal(t, "the search index rejected the update: ERROR: rejected: index: missing object_id", res.Reason,
		"the reason is the indexer's reply, without the subject or this service's wrapping")
	assert.Equal(t, "rejected", out.row(1).settledAs)
}

func TestWaitForIndex_APeerFailingTheRowIsRejected(t *testing.T) {
	out := &waitOutbox{}
	row := out.add(1, ObjectTypeBrief, "b1")
	row.peerLeased = true
	out.onPoll = func(*waitOutbox) { row.state = model.OutboxRowFailed }
	r, got := waitRelay(t, out, "OK", 2*time.Second)

	res := r.WaitForIndex(context.Background(), []int64{1})

	assert.Equal(t, domain.IndexWaitRejected, res.Outcome)
	assert.Zero(t, got.count())
}

// A transient reply answers at once rather than spending the rest of the wait; the row is
// released for the relay to retry.
func TestWaitForIndex_TransientIsPendingAtOnce(t *testing.T) {
	out := &waitOutbox{}
	out.add(1, ObjectTypeBrief, "b1")
	r, got := waitRelay(t, out, "ERROR: transient: index: opensearch unavailable", 5*time.Second)

	start := time.Now()
	res := r.WaitForIndex(context.Background(), []int64{1})

	assert.Equal(t, domain.IndexWaitPending, res.Outcome)
	assert.Equal(t, "the search index did not apply the update: ERROR: transient: index: opensearch unavailable", res.Reason)
	assert.Less(t, time.Since(start), time.Second)
	assert.Equal(t, 1, got.count(), "no retry inside the wait")
	assert.Equal(t, "retry", out.row(1).settledAs)
}

// No reply within the wait is Pending, and the row keeps its lease: the indexer may still apply
// the request, so no peer may resend it, or overtake it, before the indexer gives up.
func TestWaitForIndex_NoReplyIsPendingAndKeepsTheLease(t *testing.T) {
	out := &waitOutbox{}
	out.add(1, ObjectTypeBrief, "b1")
	r, got := waitRelay(t, out, "", 600*time.Millisecond)

	start := time.Now()
	res := r.WaitForIndex(context.Background(), []int64{1})

	assert.Equal(t, domain.IndexWaitPending, res.Outcome)
	assert.Contains(t, res.Reason, "600ms")
	assert.Less(t, time.Since(start), 1500*time.Millisecond)
	out.requireSettledAs(t, 1, "abandoned")
	assert.Equal(t, 1, got.count())
}

// A request that ends mid-send, as one does when shutdown closes its connection (the HTTP drain
// is about 2s, well inside the wait), stops the send at once. The row keeps its lease: the
// indexer may still apply the request, so the relay resends only after the lease expires.
func TestWaitForIndex_ARequestEndingMidSendIsPendingAndKeepsTheLease(t *testing.T) {
	out := &waitOutbox{}
	out.add(1, ObjectTypeBrief, "b1")
	r, got := waitRelay(t, out, "", 5*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)

	start := time.Now()
	res := r.WaitForIndex(ctx, []int64{1})

	assert.Equal(t, domain.IndexWaitPending, res.Outcome)
	assert.Less(t, time.Since(start), 1500*time.Millisecond, "the send must not outlive the request")
	out.requireSettledAs(t, 1, "abandoned")
	assert.Equal(t, 1, got.count())
}

// With nothing claimable and nothing settling, the wait ends on time without sending.
func TestWaitForIndex_ABlockedRowIsPendingAtTheEndOfTheWait(t *testing.T) {
	out := &waitOutbox{}
	out.add(1, ObjectTypeBrief, "b1").peerLeased = true
	r, got := waitRelay(t, out, "OK", 500*time.Millisecond)

	start := time.Now()
	res := r.WaitForIndex(context.Background(), []int64{1})

	assert.Equal(t, domain.IndexWaitPending, res.Outcome)
	assert.InDelta(t, 500*time.Millisecond, time.Since(start), float64(300*time.Millisecond))
	assert.Zero(t, got.count())
}

// slowResolver answers after delay, or with its context's error if that ends first.
type slowResolver struct {
	delay time.Duration
	calls int
}

func (s *slowResolver) ProjectUID(ctx context.Context, _ string) (string, error) {
	s.calls++
	select {
	case <-time.After(s.delay):
		return relayTestUID, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// The project lookup is shared with the relay, which remembers a failed lookup for every row of
// the project. A request that ends during the lookup must not leave its cancellation cached.
func TestWaitForIndex_ARequestEndingDuringTheProjectLookupLeavesNoFailureCached(t *testing.T) {
	row := campaignRow(1, "c1", "cncf")
	row.SyncRequested = true
	out := &waitOutbox{rows: []*waitRow{{msg: row}}}
	r, got := waitRelay(t, out, "OK", 5*time.Second)
	res := &slowResolver{delay: 300 * time.Millisecond}
	r.WithProjectUIDResolver(res)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)

	assert.Equal(t, domain.IndexWaitPending, r.WaitForIndex(ctx, []int64{1}).Outcome)
	out.requireSettledAs(t, 1, "released")
	assert.Zero(t, got.count(), "nothing is sent for a request that has ended")

	uid, err := r.projectUID(context.Background(), "cncf")
	require.NoError(t, err, "the relay's next lookup must not be answered with the request's cancellation")
	assert.Equal(t, relayTestUID, uid)
	assert.Equal(t, 1, res.calls, "the completed lookup is cached")
}

// The stamp is detached and bounded only by the resolver, so a slow project lookup must not hold
// the answer past the wait. The row is released unsent once the lookup returns.
func TestWaitForIndex_ASlowProjectLookupDoesNotHoldTheAnswerPastTheWait(t *testing.T) {
	row := campaignRow(1, "c1", "cncf")
	row.SyncRequested = true
	out := &waitOutbox{rows: []*waitRow{{msg: row}}}
	r, got := waitRelay(t, out, "OK", 500*time.Millisecond)
	r.WithProjectUIDResolver(&slowResolver{delay: 2 * time.Second})

	start := time.Now()
	res := r.WaitForIndex(context.Background(), []int64{1})

	assert.Equal(t, domain.IndexWaitPending, res.Outcome)
	assert.Contains(t, res.Reason, "500ms")
	assert.Less(t, time.Since(start), 800*time.Millisecond, "the answer must come when the wait ends")
	out.requireSettledAs(t, 1, "released")
	assert.Zero(t, got.count(), "a row stamped after the wait ended is not sent")
}

// A lookup that leaves less than syncMinSend of the wait is not followed by a send: the request
// could not get its reply in time, and a cut-short send would keep the row's lease.
func TestWaitForIndex_AStampLeavingTooLittleWaitReleasesTheRowUnsent(t *testing.T) {
	row := campaignRow(1, "c1", "cncf")
	row.SyncRequested = true
	out := &waitOutbox{rows: []*waitRow{{msg: row}}}
	r, got := waitRelay(t, out, "OK", 600*time.Millisecond)
	r.WithProjectUIDResolver(&slowResolver{delay: 450 * time.Millisecond})

	res := r.WaitForIndex(context.Background(), []int64{1})

	assert.Equal(t, domain.IndexWaitPending, res.Outcome)
	assert.Equal(t, "the search index did not confirm the update within 600ms", res.Reason,
		"an unsent row is the wait running out, not a failed send")
	out.requireSettledAs(t, 1, "released")
	assert.Zero(t, got.count())
}

// The wait is cut so the write as a whole answers within the budget: time the write spent
// before its rows were queued (an ad platform call) comes out of the wait.
func TestWaitForIndex_TimeSpentBeforeTheWaitComesOutOfTheBudget(t *testing.T) {
	out := &waitOutbox{}
	out.add(1, ObjectTypeBrief, "b1").peerLeased = true
	r, _ := waitRelay(t, out, "OK", 5*time.Second)
	r.syncBudget = 700 * time.Millisecond
	ctx, _ := domain.WithIndexWait(context.Background())
	time.Sleep(400 * time.Millisecond)

	start := time.Now()
	res := r.WaitForIndex(ctx, []int64{1})

	assert.Equal(t, domain.IndexWaitPending, res.Outcome)
	assert.InDelta(t, 300*time.Millisecond, time.Since(start), float64(150*time.Millisecond))
	assert.Equal(t, "the search index did not confirm the update within 300ms", res.Reason)
}

// A write that used the whole budget before its rows were queued answers at once.
func TestWaitForIndex_AWriteThatUsedTheBudgetAnswersAtOnce(t *testing.T) {
	out := &waitOutbox{}
	out.add(1, ObjectTypeBrief, "b1").peerLeased = true
	r, got := waitRelay(t, out, "OK", 5*time.Second)
	r.syncBudget = 100 * time.Millisecond
	ctx, _ := domain.WithIndexWait(context.Background())
	time.Sleep(150 * time.Millisecond)

	start := time.Now()
	res := r.WaitForIndex(ctx, []int64{1})

	assert.Equal(t, domain.IndexWaitPending, res.Outcome)
	assert.Less(t, time.Since(start), 100*time.Millisecond)
	assert.Zero(t, got.count())
}

// stuckStatesOutbox never answers a state read until its context ends.
type stuckStatesOutbox struct{ *waitOutbox }

func (s stuckStatesOutbox) IndexMessageStates(ctx context.Context, _ []int64) (map[int64]model.OutboxRowState, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestWaitForIndex_AStuckStateReadDoesNotHoldTheRequest(t *testing.T) {
	inner := &waitOutbox{}
	inner.add(1, ObjectTypeBrief, "b1").peerLeased = true
	s := runNATS(t)
	p := newTestPublisher(t, s, WithRequestReply(2*time.Second))
	r := NewRelay(stuckStatesOutbox{inner}, p, "Bearer service-token").WithSyncWait(300 * time.Millisecond)

	done := make(chan domain.IndexWaitResult, 1)
	go func() { done <- r.WaitForIndex(context.Background(), []int64{1}) }()

	select {
	case res := <-done:
		assert.Equal(t, domain.IndexWaitPending, res.Outcome)
	case <-time.After(300*time.Millisecond + syncStateReadTimeout + 500*time.Millisecond):
		t.Fatal("WaitForIndex outlived its wait and one bounded state read: no read may start after the wait ends")
	}
}

// A send that fails without an indexer reply (here, no indexer is listening) is answered with a
// fixed reason: the response body must not carry the subject or the client's error text.
func TestWaitForIndex_AFailedSendKeepsInternalDetailOutOfTheReason(t *testing.T) {
	out := &waitOutbox{}
	out.add(1, ObjectTypeBrief, "b1")
	s := runNATS(t)
	p := newTestPublisher(t, s, WithRequestReply(2*time.Second))
	r := NewRelay(out, p, "Bearer service-token").WithSyncWait(2 * time.Second)

	res := r.WaitForIndex(context.Background(), []int64{1})

	assert.Equal(t, domain.IndexWaitPending, res.Outcome)
	assert.Equal(t, "the search index did not apply the update", res.Reason)
}

func TestIndexWaitEnabled_NamesWhyNot(t *testing.T) {
	s := runNATS(t)
	on := newTestPublisher(t, s, WithRequestReply(2*time.Second))
	off := newTestPublisher(t, s)

	ok, _ := NewRelay(&waitOutbox{}, on, "Bearer t").IndexWaitEnabled()
	assert.True(t, ok)

	for name, r := range map[string]*Relay{
		"request/reply off":     NewRelay(&waitOutbox{}, off, "Bearer t"),
		"noop publisher":        NewRelay(&waitOutbox{}, Noop{}, "Bearer t"),
		"no service credential": NewRelay(&waitOutbox{}, on, "  "),
		"outbox without by-id":  NewRelay(&fakeOutbox{}, on, "Bearer t"),
	} {
		ok, reason := r.IndexWaitEnabled()
		assert.False(t, ok, name)
		assert.NotEmpty(t, reason, name)
	}
}

func TestWithSyncWait_DefaultsAndCaps(t *testing.T) {
	r := NewRelay(&waitOutbox{}, nil, "")
	assert.Equal(t, 10*time.Second, r.effectiveSyncWait())
	assert.Equal(t, 3*time.Second, r.WithSyncWait(3*time.Second).effectiveSyncWait())
	assert.Equal(t, 30*time.Second, r.WithSyncWait(time.Minute).effectiveSyncWait())
}
