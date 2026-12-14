// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	natsserver "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// runNATS starts an in-process nats-server on a random port for one test.
func runNATS(t *testing.T) *server.Server {
	t.Helper()
	opts := natsserver.DefaultTestOptions
	opts.Port = -1
	s := natsserver.RunServer(&opts)
	t.Cleanup(s.Shutdown)
	return s
}

// received is what a responder saw.
type received struct {
	mu       sync.Mutex
	subjects []string
	payloads [][]byte
}

func (r *received) add(m *nats.Msg) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.subjects = append(r.subjects, m.Subject)
	r.payloads = append(r.payloads, append([]byte(nil), m.Data...))
}

func (r *received) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.subjects)
}

// respond subscribes to subject and answers every request with reply. An empty reply means
// the responder receives but never answers.
func respond(t *testing.T, s *server.Server, subject, reply string) *received {
	t.Helper()
	nc, err := nats.Connect(s.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	got := &received{}
	_, err = nc.Subscribe(subject, func(m *nats.Msg) {
		got.add(m)
		if reply != "" {
			_ = m.Respond([]byte(reply))
		}
	})
	require.NoError(t, err)
	require.NoError(t, nc.Flush())
	return got
}

func newTestPublisher(t *testing.T, s *server.Server, opts ...PublisherOption) *NATSPublisher {
	t.Helper()
	p, err := NewNATSPublisher(s.ClientURL(), opts...)
	require.NoError(t, err)
	np, ok := p.(*NATSPublisher)
	require.True(t, ok)
	t.Cleanup(np.Close)
	return np
}

func storedBrief(t *testing.T) []byte {
	t.Helper()
	raw, err := json.Marshal(NewTransaction(ActionUpdated, ObjectTypeBrief, "b1", "cncf", "Bearer t", BriefDoc{ID: "b1", ProjectID: "cncf", Version: 3}, "kubecon"))
	require.NoError(t, err)
	return raw
}

// The indexer's reply classes decide what happens to the outbox row: OK retires it, a
// rejection moves it to failed, and anything else (transient, unexpected, no reply) leaves it
// pending for the existing backoff.
func TestPublishRaw_RequestReplyClassifiesTheIndexersReply(t *testing.T) {
	cases := []struct {
		name     string
		reply    string
		ok       bool
		rejected bool
	}{
		{name: "OK retires the row", reply: "OK", ok: true},
		{name: "rejected moves it to failed", reply: "ERROR: rejected: index: missing object_id", rejected: true},
		{name: "transient keeps it pending", reply: "ERROR: transient: index: opensearch unavailable"},
		{name: "an unexpected reply keeps it pending", reply: "ERROR: something new"},
		{name: "a padded OK is not OK", reply: " OK"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := runNATS(t)
			got := respond(t, s, "lfx.indexer.index.>", tc.reply)
			p := newTestPublisher(t, s, WithRequestReply(2*time.Second))

			err := p.PublishRaw(context.Background(), ObjectTypeBrief, "b1", storedBrief(t))

			require.Equal(t, 1, got.count())
			assert.Equal(t, "lfx.indexer.index.campaign_brief", got.subjects[0])
			if tc.ok {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, tc.rejected, errors.Is(err, model.ErrIndexMessageRejected), "error %v", err)
		})
	}
}

// No reply within the wait and no responder at all are both "unknown": the row stays pending.
func TestPublishRaw_RequestReplyWithoutAReplyKeepsTheRowPending(t *testing.T) {
	t.Run("no reply within the wait", func(t *testing.T) {
		s := runNATS(t)
		got := respond(t, s, "lfx.indexer.index.>", "")
		p := newTestPublisher(t, s, WithRequestReply(200*time.Millisecond))

		err := p.PublishRaw(context.Background(), ObjectTypeBrief, "b1", storedBrief(t))

		require.Error(t, err)
		assert.Equal(t, 1, got.count())
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.NotErrorIs(t, err, model.ErrIndexMessageRejected)
		assert.NotErrorIs(t, err, model.ErrIndexDeliveryAbandoned, "the whole wait was served")
	})
	t.Run("no responders", func(t *testing.T) {
		s := runNATS(t)
		p := newTestPublisher(t, s, WithRequestReply(2*time.Second))

		err := p.PublishRaw(context.Background(), ObjectTypeBrief, "b1", storedBrief(t))

		require.Error(t, err)
		assert.ErrorIs(t, err, nats.ErrNoResponders)
		assert.NotErrorIs(t, err, model.ErrIndexMessageRejected)
	})
}

// A request is only sent when the caller's deadline leaves a whole wait: work before the send
// (the project UID lookup, the per-object lock) can use up the time the start budget reserved.
func TestPublishRaw_RequestReplyNeverStartsARequestItCannotWaitOut(t *testing.T) {
	s := runNATS(t)
	got := respond(t, s, "lfx.indexer.index.>", "OK")
	p := newTestPublisher(t, s, WithRequestReply(2*time.Second))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	err := p.PublishRaw(ctx, ObjectTypeBrief, "b1", storedBrief(t))

	require.Error(t, err)
	assert.Zero(t, got.count(), "nothing may reach the indexer")
	assert.NotErrorIs(t, err, model.ErrIndexMessageRejected)
	assert.NotErrorIs(t, err, model.ErrIndexDeliveryAbandoned, "an unsent request has nothing in flight")
}

// A request cut short by the caller (Relay.Stop) may still be applying on the indexer, so the
// error says so and the outbox keeps the row's lease instead of letting another pod resend it.
func TestPublishRaw_RequestReplyCancelledMidRequestIsAbandoned(t *testing.T) {
	s := runNATS(t)
	got := respond(t, s, "lfx.indexer.index.>", "")
	p := newTestPublisher(t, s, WithRequestReply(5*time.Second))
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)

	err := p.PublishRaw(ctx, ObjectTypeBrief, "b1", storedBrief(t))

	require.Error(t, err)
	assert.Equal(t, 1, got.count())
	assert.ErrorIs(t, err, model.ErrIndexDeliveryAbandoned)
	assert.NotErrorIs(t, err, model.ErrIndexMessageRejected)
}

// A connection closed while the request waits ends it with ErrConnectionClosed and a live
// context. The indexer may still be applying it, so it is abandoned like a cancelled request.
func TestPublishRaw_RequestReplyConnectionClosedMidRequestIsAbandoned(t *testing.T) {
	s := runNATS(t)
	got := respond(t, s, "lfx.indexer.index.>", "")
	p := newTestPublisher(t, s, WithRequestReply(5*time.Second))
	go func() {
		for got.count() == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		p.Conn().Close()
	}()

	err := p.PublishRaw(context.Background(), ObjectTypeBrief, "b1", storedBrief(t))

	require.Error(t, err)
	assert.Equal(t, 1, got.count())
	assert.ErrorIs(t, err, nats.ErrConnectionClosed)
	assert.ErrorIs(t, err, model.ErrIndexDeliveryAbandoned)
}

// A request sent while the connection is down must fail at once rather than wait in nats.go's
// reconnect buffer: cancelling it removes only the reply waiter, so a buffered request would
// reach the indexer on reconnect, after its row was retried and possibly after a later row.
func TestPublishRaw_RequestReplyIsNeverDeliveredAfterAReconnect(t *testing.T) {
	opts := natsserver.DefaultTestOptions
	opts.Port = -1
	s := natsserver.RunServer(&opts)
	port := s.Addr().(*net.TCPAddr).Port
	p := newTestPublisher(t, s, WithRequestReply(300*time.Millisecond))

	s.Shutdown()
	require.Eventually(t, p.Conn().IsReconnecting, 5*time.Second, 10*time.Millisecond)

	err := p.PublishRaw(context.Background(), ObjectTypeBrief, "b1", storedBrief(t))

	require.Error(t, err)
	assert.ErrorIs(t, err, nats.ErrReconnectBufExceeded, "the request must not be buffered")
	assert.NotErrorIs(t, err, model.ErrIndexMessageRejected)
	assert.NotErrorIs(t, err, model.ErrIndexDeliveryAbandoned)

	opts.Port = port
	s = natsserver.RunServer(&opts)
	t.Cleanup(s.Shutdown)
	got := respond(t, s, "lfx.indexer.index.>", "OK")
	require.Eventually(t, p.Conn().IsConnected, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, p.Conn().Flush())
	time.Sleep(200 * time.Millisecond)
	assert.Zero(t, got.count(), "the failed request must never reach the indexer")
}

// Neither subject keeps nats.go's reconnect buffer (#776): a buffered legacy request could be
// stored after its row was superseded and its successor sent.
func TestNewNATSPublisher_ReconnectBufferFollowsTheSwitch(t *testing.T) {
	s := runNATS(t)
	assert.Equal(t, -1, newTestPublisher(t, s).Conn().Opts.ReconnectBufSize)
	assert.Equal(t, -1, newTestPublisher(t, s, WithRequestReply(0)).Conn().Opts.ReconnectBufSize)
}

// The legacy subject fails at once while reconnecting, and the failed request never reaches the
// stream after the reconnect (#776).
func TestPublishRaw_LegacyIsNeverDeliveredAfterAReconnect(t *testing.T) {
	opts := natsserver.DefaultTestOptions
	opts.Port = -1
	s := natsserver.RunServer(&opts)
	port := s.Addr().(*net.TCPAddr).Port
	p := newTestPublisher(t, s, WithAckTimeout(300*time.Millisecond))

	s.Shutdown()
	require.Eventually(t, p.Conn().IsReconnecting, 5*time.Second, 10*time.Millisecond)

	err := p.PublishRaw(context.Background(), ObjectTypeBrief, "b1", storedBrief(t))

	require.Error(t, err)
	assert.ErrorIs(t, err, nats.ErrReconnectBufExceeded, "the request must not be buffered")

	opts.Port = port
	s = natsserver.RunServer(&opts)
	t.Cleanup(s.Shutdown)
	got := respond(t, s, "lfx.index.>", "OK")
	require.Eventually(t, p.Conn().IsConnected, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, p.Conn().Flush())
	time.Sleep(200 * time.Millisecond)
	assert.Zero(t, got.count(), "the failed request must never reach the indexer")
}

// With the switch on, nothing reaches lfx.index.*.
func TestPublishRaw_RequestReplyNeverUsesTheLegacySubject(t *testing.T) {
	s := runNATS(t)
	legacy := respond(t, s, "lfx.index.>", "OK")
	got := respond(t, s, "lfx.indexer.index.>", "OK")
	p := newTestPublisher(t, s, WithRequestReply(2*time.Second))

	require.NoError(t, p.PublishRaw(context.Background(), ObjectTypeCampaign, "c1", storedBrief(t)))

	assert.Equal(t, []string{"lfx.indexer.index.campaign"}, got.subjects)
	assert.Zero(t, legacy.count())
}

// With the switch off, behavior is today's: lfx.index.<type>, and any reply other than OK,
// including the new "rejected" form, leaves the row pending rather than failed.
func TestPublishRaw_LegacySubjectKeepsEveryNonOKReplyPending(t *testing.T) {
	for reply, ok := range map[string]bool{
		"OK":                       true,
		"ERROR: rejected: invalid": false,
		"ERROR: something":         false,
	} {
		t.Run(reply, func(t *testing.T) {
			s := runNATS(t)
			got := respond(t, s, "lfx.index.>", reply)
			p := newTestPublisher(t, s)

			err := p.PublishRaw(context.Background(), ObjectTypeBrief, "b1", storedBrief(t))

			assert.Equal(t, []string{"lfx.index.campaign_brief"}, got.subjects)
			if ok {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.NotErrorIs(t, err, model.ErrIndexMessageRejected, "the legacy reply carries no class")
		})
	}
}

// The relay sizes its pass budget on RequestWait, so it must report the wait PublishRaw uses.
func TestRequestWait(t *testing.T) {
	assert.Equal(t, DefaultRequestTimeout, (&NATSPublisher{}).RequestWait(), "switch off: the legacy subject waits as long (#776)")
	assert.Zero(t, Noop{}.RequestWait(), "Noop fails at once")

	for name, tc := range map[string]struct{ in, want time.Duration }{
		"configured":                 {in: 7 * time.Second, want: 7 * time.Second},
		"unset uses the default":     {in: 0, want: DefaultRequestTimeout},
		"negative uses default":      {in: -time.Second, want: DefaultRequestTimeout},
		"an audited indexer's wait":  {in: 250 * time.Second, want: 250 * time.Second},
		"past the ceiling is capped": {in: maxRequestTimeout + time.Minute, want: maxRequestTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			p := &NATSPublisher{}
			WithRequestReply(tc.in)(p)
			assert.Equal(t, tc.want, p.RequestWait())
		})
	}
}

// The indexer's contract: producers must wait longer than its INDEXER_REQUEST_TIMEOUT (48.2s
// by default) before treating a missing reply as lost.
func TestDefaultRequestTimeoutOutwaitsTheIndexer(t *testing.T) {
	assert.Equal(t, 48200*time.Millisecond, indexerDefaultRequestTimeout)
	assert.Greater(t, DefaultRequestTimeout, indexerDefaultRequestTimeout)
	pass, _ := relaySizes(DefaultRequestTimeout)
	assert.Less(t, DefaultRequestTimeout, pass, "a pass must be able to start one request")
}

// decodeUseNumber decodes JSON into a generic tree, keeping every number's literal.
func decodeUseNumber(t *testing.T, raw []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	require.NoError(t, dec.Decode(&v))
	return v
}

// The helper re-marshals a typed types.IndexRequest, so the stamped payload is decoded into
// one. This pins that decode and re-encode keep every field and every number literal of the
// three stored shapes, with and without the project-UID rewrite.
func TestDecodeIndexRequest_KeepsEveryFieldOfTheStoredShapes(t *testing.T) {
	bid := 1.25
	strategy := "MANUAL_CPC"
	stage := "awareness"
	tactic := "retargeting"
	created := "2026-12-02T10:00:00Z"
	nested := json.RawMessage(`{"capacity":12345678901234567890,"fee":19.990,"ratio":1e21,"tags":["<a>&b"],"null":null,"nested":{"x":-0.5}}`)
	shapes := map[string]Transaction{
		"brief": NewTransaction(ActionUpdated, ObjectTypeBrief, "b1", "cncf", "", BriefDoc{
			ID: "b1", ProjectID: "cncf", ProgramType: "events", EventSlug: "kubecon", DeliveryType: "email",
			Stage: "", URL: "https://example.test/e?a=1&b=2", Status: "approved", Version: 9007199254740993,
			Platforms: []string{"google-ads", "linkedin-ads"}, EventDetails: nested, Copy: nested,
			Keywords: []any{"k8s", "cloud"}, Targeting: map[string]any{"geo": []any{"US"}},
		}, "kubecon", "KubeCon EU"),
		"campaign": NewTransaction(ActionCreated, ObjectTypeCampaign, "c1", "cncf", "", CampaignDoc{
			ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: "google-ads", PlatformCampaignID: "123",
			CampaignName: "Name", Status: "created", SlotVersion: 2, BiddingStrategy: &strategy, MaxCPCBid: &bid,
			Adopted: true, Variant: "search", FunnelStage: &stage, Tactic: &tactic, CreatedAt: &created, Version: 4,
		}, "Name"),
		"delete": NewTransaction(ActionDeleted, ObjectTypeBrief, "b1", "cncf", "", nil, "kubecon"),
	}
	relays := map[string]*Relay{
		"as written":        NewRelay(nil, nil, "Bearer service-token"),
		"project UID keyed": NewRelay(nil, nil, "Bearer service-token").WithProjectUIDResolver(&fakeResolver{uids: map[string]string{"cncf": relayTestUID}}),
	}
	for name, tx := range shapes {
		for mode, relay := range relays {
			t.Run(name+"/"+mode, func(t *testing.T) {
				stored, err := json.Marshal(tx)
				require.NoError(t, err)
				stamped, err := relay.stamp(context.Background(), stored)
				require.NoError(t, err)

				req, err := decodeIndexRequest(stamped)
				require.NoError(t, err)
				reencoded, err := json.Marshal(req)
				require.NoError(t, err)

				assert.Equal(t, decodeUseNumber(t, stamped), decodeUseNumber(t, reencoded))
			})
		}
	}

	// Why UseNumber: a plain decode turns numbers into float64 and re-encodes them differently.
	var plain map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"n":12345678901234567890}`), &plain))
	again, err := json.Marshal(plain)
	require.NoError(t, err)
	assert.NotEqual(t, `{"n":12345678901234567890}`, string(again))
}
