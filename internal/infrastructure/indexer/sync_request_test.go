// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// syncField returns the request's sync value and whether the field was sent at all.
func syncField(t *testing.T, raw []byte) (value, present bool) {
	t.Helper()
	var msg map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &msg))
	v, ok := msg["sync"]
	if !ok {
		return false, false
	}
	require.NoError(t, json.Unmarshal(v, &value))
	return value, true
}

// sync is set on the request only when asked, and never reaches the legacy subject.
func TestSendIndexRequestWithin_SetsSyncOnlyWhenAsked(t *testing.T) {
	s := runNATS(t)
	got := respond(t, s, "lfx.indexer.index.>", "OK")
	p := newTestPublisher(t, s, WithRequestReply(2*time.Second))

	require.NoError(t, p.SendIndexRequestWithin(context.Background(), ObjectTypeBrief, "b1", storedBrief(t), time.Second, true))
	require.NoError(t, p.SendIndexRequestWithin(context.Background(), ObjectTypeBrief, "b1", storedBrief(t), time.Second, false))
	require.NoError(t, p.PublishRaw(context.Background(), ObjectTypeBrief, "b1", storedBrief(t)))

	require.Equal(t, 3, got.count())
	v, present := syncField(t, got.payloads[0])
	assert.True(t, present && v, "an X-Sync delivery must ask the indexer to refresh before replying")
	_, present = syncField(t, got.payloads[1])
	assert.False(t, present, "sync is omitted unless asked")
	_, present = syncField(t, got.payloads[2])
	assert.False(t, present, "PublishRaw never asks for sync")
}

// A wait shorter than the request timeout ends before the indexer gives up, so no reply within
// it is abandoned: the outbox keeps the lease rather than letting a peer resend the row.
func TestSendIndexRequestWithin_ShortWaitWithoutAReplyIsAbandoned(t *testing.T) {
	s := runNATS(t)
	got := respond(t, s, "lfx.indexer.index.>", "")
	p := newTestPublisher(t, s, WithRequestReply(5*time.Second))

	start := time.Now()
	err := p.SendIndexRequestWithin(context.Background(), ObjectTypeBrief, "b1", storedBrief(t), 200*time.Millisecond, true)

	require.Error(t, err)
	assert.Less(t, time.Since(start), 2*time.Second, "the short wait bounds the request")
	assert.Equal(t, 1, got.count())
	assert.ErrorIs(t, err, model.ErrIndexDeliveryAbandoned)
	assert.NotErrorIs(t, err, model.ErrIndexMessageRejected)
}

// A wait above the request timeout is held to it, so a full wait still releases the lease on
// no reply, as the relay's deliveries do.
func TestSendIndexRequestWithin_FullWaitWithoutAReplyIsNotAbandoned(t *testing.T) {
	s := runNATS(t)
	respond(t, s, "lfx.indexer.index.>", "")
	p := newTestPublisher(t, s, WithRequestReply(200*time.Millisecond))

	err := p.SendIndexRequestWithin(context.Background(), ObjectTypeBrief, "b1", storedBrief(t), time.Minute, true)

	require.Error(t, err)
	assert.NotErrorIs(t, err, model.ErrIndexDeliveryAbandoned, "the whole request timeout was served")
}

// The reply classes map exactly as PublishRaw's do.
func TestSendIndexRequestWithin_ClassifiesRepliesLikePublishRaw(t *testing.T) {
	for reply, rejected := range map[string]bool{
		"ERROR: rejected: index: missing object_id":       true,
		"ERROR: transient: index: opensearch unavailable": false,
	} {
		t.Run(reply, func(t *testing.T) {
			s := runNATS(t)
			respond(t, s, "lfx.indexer.index.>", reply)
			p := newTestPublisher(t, s, WithRequestReply(2*time.Second))

			err := p.SendIndexRequestWithin(context.Background(), ObjectTypeBrief, "b1", storedBrief(t), time.Second, true)

			require.Error(t, err)
			assert.Equal(t, rejected, errors.Is(err, model.ErrIndexMessageRejected), "error %v", err)
			assert.NotErrorIs(t, err, model.ErrIndexDeliveryAbandoned)
		})
	}
}

// With the switch off nothing is sent: the legacy subject has no completion signal and rejects
// a sync field.
func TestSendIndexRequestWithin_RefusesWhenRequestReplyIsOff(t *testing.T) {
	s := runNATS(t)
	legacy := respond(t, s, "lfx.index.>", "OK")
	got := respond(t, s, "lfx.indexer.index.>", "OK")
	p := newTestPublisher(t, s)

	err := p.SendIndexRequestWithin(context.Background(), ObjectTypeBrief, "b1", storedBrief(t), time.Second, true)

	require.ErrorIs(t, err, errRequestReplyOff)
	assert.False(t, p.RequestReplyEnabled())
	assert.Zero(t, got.count())
	assert.Zero(t, legacy.count())
}

// The relay sends a sync_requested row with sync, and every other row without it.
func TestRelay_SendsSyncRequestedRowsWithSync(t *testing.T) {
	s := runNATS(t)
	got := respond(t, s, "lfx.indexer.index.>", "OK")
	p := newTestPublisher(t, s, WithRequestReply(2*time.Second))
	synced := outboxMsg(1, ObjectTypeBrief)
	synced.SyncRequested = true
	plain := outboxMsg(2, ObjectTypeCampaign)
	out := &fakeOutbox{pending: []*model.OutboxMessage{synced, plain}}

	NewRelay(out, p, "Bearer service-token").drain(context.Background())

	require.Equal(t, []int64{1, 2}, out.published)
	require.Equal(t, 2, got.count())
	v, present := syncField(t, got.payloads[0])
	assert.True(t, present && v, "a sync_requested row is sent with sync")
	_, present = syncField(t, got.payloads[1])
	assert.False(t, present, "a row without X-Sync is sent without sync")
}

// With the switch off the relay sends a sync_requested row on the legacy subject without sync.
func TestRelay_LegacyDeliveryNeverCarriesSync(t *testing.T) {
	s := runNATS(t)
	legacy := respond(t, s, "lfx.index.>", "OK")
	p := newTestPublisher(t, s)
	row := outboxMsg(1, ObjectTypeBrief)
	row.SyncRequested = true
	out := &fakeOutbox{pending: []*model.OutboxMessage{row}}

	NewRelay(out, p, "Bearer service-token").drain(context.Background())

	require.Equal(t, []int64{1}, out.published)
	require.Equal(t, 1, legacy.count())
	_, present := syncField(t, legacy.payloads[0])
	assert.False(t, present)
}
