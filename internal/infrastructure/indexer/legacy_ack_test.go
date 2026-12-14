// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package indexer

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	natsserver "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// runJetStream starts an in-process nats-server with JetStream and a stream named name
// capturing lfx.index.>, the shape the deployed indexer uses (its index-events stream).
func runJetStream(t *testing.T, name string, cfg func(*nats.StreamConfig)) *server.Server {
	t.Helper()
	opts := natsserver.DefaultTestOptions
	opts.Port = -1
	opts.JetStream = true
	opts.StoreDir = t.TempDir()
	s := natsserver.RunServer(&opts)
	t.Cleanup(s.Shutdown)

	nc, err := nats.Connect(s.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := nc.JetStream()
	require.NoError(t, err)
	sc := &nats.StreamConfig{Name: name, Subjects: []string{"lfx.index.>"}, Storage: nats.MemoryStorage}
	if cfg != nil {
		cfg(sc)
	}
	_, err = js.AddStream(sc)
	require.NoError(t, err)
	return s
}

// #776. The deployed indexer reads lfx.index.> only through its index-events JetStream stream,
// so a request on that subject is answered by JetStream with a PubAck, never with the indexer's
// "OK". Before the fix that reply was read as a rejection: every legacy row stayed pending, was
// stored (and applied) again on every retry, and held back its resource's later rows for good.
func TestPublishRaw_LegacySubjectAcceptsTheIndexStreamsPubAck(t *testing.T) {
	s := runJetStream(t, "index-events", nil)
	p := newTestPublisher(t, s, WithAckTimeout(2*time.Second))

	err := p.PublishRaw(context.Background(), ObjectTypeCampaign, "c1", storedBrief(t))

	require.NoError(t, err, "a PubAck from the indexer's stream means the message is stored for the indexer")
}

// Only the indexer's own stream counts, and a PubAck carrying an error is a refusal.
func TestPublishRaw_LegacySubjectRefusesOtherPubAcks(t *testing.T) {
	t.Run("another stream", func(t *testing.T) {
		s := runJetStream(t, "someone-elses-stream", nil)
		p := newTestPublisher(t, s, WithAckTimeout(2*time.Second))

		err := p.PublishRaw(context.Background(), ObjectTypeCampaign, "c1", storedBrief(t))

		require.Error(t, err, "a stream the indexer does not read is not delivery")
		assert.Contains(t, err.Error(), "someone-elses-stream")
	})
	t.Run("an error PubAck", func(t *testing.T) {
		s := runJetStream(t, "index-events", func(c *nats.StreamConfig) {
			c.MaxMsgs = 1
			c.Discard = nats.DiscardNew
		})
		p := newTestPublisher(t, s, WithAckTimeout(2*time.Second))
		require.NoError(t, p.PublishRaw(context.Background(), ObjectTypeCampaign, "c1", storedBrief(t)))

		err := p.PublishRaw(context.Background(), ObjectTypeCampaign, "c2", storedBrief(t))

		require.Error(t, err, "a full stream refused the message")
		assert.Contains(t, err.Error(), "rejected the message")
	})
}

func TestIsIndexStreamPubAck(t *testing.T) {
	for reply, want := range map[string]bool{
		`{"stream":"index-events","seq":7}`:                    true,
		`{"stream":"index-events","domain":"hub","seq":7}`:     true,
		`{"stream":"index-events","seq":7,"duplicate":true}`:   true,
		`{"stream":"index-events","seq":0}`:                    false,
		`{"stream":"other","seq":7}`:                           false,
		`{"error":{"code":503,"description":"no space"}}`:      false,
		`{"stream":"index-events","seq":7,"error":{"code":1}}`: false,
		`OK`:                       false,
		`ERROR: rejected: invalid`: false,
		``:                         false,
	} {
		assert.Equal(t, want, isIndexStreamPubAck([]byte(reply)), reply)
	}
}

// A wait that runs out with no reply is named (model.ErrIndexAckTimeout) on both subjects, so
// the outbox log can tell "the indexer may have applied it" from every other failure. It is
// never a rejection, and a context that ended first is not a timeout.
func TestPublishRaw_NoReplyWithinTheWaitIsAnAckTimeout(t *testing.T) {
	t.Run("legacy subject", func(t *testing.T) {
		s := runNATS(t)
		got := respond(t, s, "lfx.index.>", "")
		p := newTestPublisher(t, s, WithAckTimeout(200*time.Millisecond))

		err := p.PublishRaw(context.Background(), ObjectTypeBrief, "b1", storedBrief(t))

		require.Error(t, err)
		assert.Equal(t, 1, got.count())
		assert.ErrorIs(t, err, model.ErrIndexAckTimeout)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.NotErrorIs(t, err, model.ErrIndexMessageRejected)
	})
	t.Run("request/reply subject", func(t *testing.T) {
		s := runNATS(t)
		_ = respond(t, s, "lfx.indexer.index.>", "")
		p := newTestPublisher(t, s, WithRequestReply(200*time.Millisecond))

		err := p.PublishRaw(context.Background(), ObjectTypeBrief, "b1", storedBrief(t))

		require.Error(t, err)
		assert.ErrorIs(t, err, model.ErrIndexAckTimeout)
		assert.NotErrorIs(t, err, model.ErrIndexDeliveryAbandoned)
	})
	t.Run("no responders is not a timeout", func(t *testing.T) {
		s := runNATS(t)
		p := newTestPublisher(t, s, WithAckTimeout(time.Second))

		err := p.PublishRaw(context.Background(), ObjectTypeBrief, "b1", storedBrief(t))

		require.Error(t, err)
		assert.ErrorIs(t, err, nats.ErrNoResponders)
		assert.NotErrorIs(t, err, model.ErrIndexAckTimeout)
	})
}

// A legacy request cut short by the caller, or by its connection closing, may already be stored
// for the indexer: it is abandoned, so the outbox keeps its lease and nothing for the resource is
// sent or superseded past it until the lease expires (#776). It is not a timeout or a rejection.
func TestPublishRaw_LegacyInterruptedRequestIsAbandoned(t *testing.T) {
	t.Run("caller cancelled mid-request", func(t *testing.T) {
		s := runNATS(t)
		got := respond(t, s, "lfx.index.>", "")
		p := newTestPublisher(t, s, WithAckTimeout(5*time.Second))
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(100*time.Millisecond, cancel)

		err := p.PublishRaw(ctx, ObjectTypeBrief, "b1", storedBrief(t))

		require.Error(t, err)
		assert.Equal(t, 1, got.count(), "the request was sent")
		assert.ErrorIs(t, err, model.ErrIndexDeliveryAbandoned)
		assert.NotErrorIs(t, err, model.ErrIndexAckTimeout)
		assert.NotErrorIs(t, err, model.ErrIndexMessageRejected)
	})
	t.Run("connection closed mid-request", func(t *testing.T) {
		s := runNATS(t)
		_ = respond(t, s, "lfx.index.>", "")
		p := newTestPublisher(t, s, WithAckTimeout(5*time.Second))
		time.AfterFunc(100*time.Millisecond, p.Conn().Close)

		err := p.PublishRaw(context.Background(), ObjectTypeBrief, "b1", storedBrief(t))

		require.Error(t, err)
		assert.ErrorIs(t, err, nats.ErrConnectionClosed)
		assert.ErrorIs(t, err, model.ErrIndexDeliveryAbandoned)
	})
	t.Run("no responders is not abandoned", func(t *testing.T) {
		s := runNATS(t)
		p := newTestPublisher(t, s, WithAckTimeout(time.Second))

		err := p.PublishRaw(context.Background(), ObjectTypeBrief, "b1", storedBrief(t))

		require.Error(t, err)
		assert.NotErrorIs(t, err, model.ErrIndexDeliveryAbandoned, "nothing was stored")
	})
}

func TestAckTimedOut(t *testing.T) {
	live := context.Background()
	ended, cancel := context.WithCancel(context.Background())
	cancel()

	assert.True(t, ackTimedOut(live, context.DeadlineExceeded))
	assert.True(t, ackTimedOut(live, nats.ErrTimeout))
	assert.False(t, ackTimedOut(live, nats.ErrNoResponders))
	assert.False(t, ackTimedOut(live, errors.New("ERROR: transient")))
	assert.False(t, ackTimedOut(ended, context.DeadlineExceeded), "the caller's context ended first: not this wait's timeout")
}

// The legacy subject waits as long as request/reply (#776): an indexer answering it replies only
// after its refresh. INDEXER_REQUEST_TIMEOUT sets it, with the same default and ceiling.
func TestWithAckTimeout(t *testing.T) {
	for name, tc := range map[string]struct{ in, want time.Duration }{
		"configured":                 {in: 55 * time.Second, want: 55 * time.Second},
		"unset uses the default":     {in: 0, want: DefaultRequestTimeout},
		"past the ceiling is capped": {in: maxRequestTimeout + time.Minute, want: maxRequestTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			p := &NATSPublisher{}
			WithAckTimeout(tc.in)(p)
			assert.False(t, p.requestReply, "the ACK wait must not turn request/reply on")
			assert.Equal(t, tc.want, p.RequestWait())
		})
	}
}

type staticStaleScanner struct {
	rows  []model.StaleOutboxMessage
	err   error
	calls int
}

func (s *staticStaleScanner) StalePendingIndexMessages(context.Context, time.Duration, int) ([]model.StaleOutboxMessage, error) {
	s.calls++
	return s.rows, s.err
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// The stale scan's summary line is the one to alert on; the per-row lines name the resources.
func TestScanStaleIndexMessagesLogsASummaryAndEachRow(t *testing.T) {
	buf := captureLogs(t)
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	last := now.Add(-time.Hour)
	scanner := &staticStaleScanner{rows: []model.StaleOutboxMessage{
		{ID: 1, ObjectType: "campaign", ObjectID: "46961aec", Attempts: 9, LastError: "no ack", CreatedAt: now.Add(-26 * time.Hour), LastAttemptAt: &last},
		{ID: 2, ObjectType: "campaign", ObjectID: "377ac83e", Attempts: 0, CreatedAt: now.Add(-11 * time.Minute)},
	}}

	scanStaleIndexMessages(context.Background(), scanner, now)

	out := buf.String()
	assert.Contains(t, out, `msg="index outbox rows pending past the stale threshold" count=2 truncated=false threshold=10m0s oldest_age=26h0m0s`)
	assert.Equal(t, 2, strings.Count(out, `msg="index outbox row pending past the stale threshold"`))
	assert.Contains(t, out, "message_id=1 object_type=campaign object_id=46961aec attempts=9 age=26h0m0s")
	assert.Contains(t, out, `last_error="no ack"`)
}

func TestScanStaleIndexMessagesIsQuietWhenNothingIsStale(t *testing.T) {
	buf := captureLogs(t)
	scanStaleIndexMessages(context.Background(), &staticStaleScanner{}, time.Now())
	assert.Empty(t, buf.String())
}

// storedOnlyPublisher acknowledges like the legacy subject: stored, not yet applied.
type storedOnlyPublisher struct{ capturingPublisher }

func (*storedOnlyPublisher) AckMeansStoredOnly() bool { return true }

// spacingOutbox records the spacing each drain asked for.
type spacingOutbox struct {
	*fakeOutbox
	spacings []time.Duration
}

func (s *spacingOutbox) DrainPendingIndexMessagesSpaced(ctx context.Context, limit int, lease, spacing time.Duration, deliver func(context.Context, *model.OutboxMessage) error) (int, int, error) {
	s.spacings = append(s.spacings, spacing)
	return s.DrainPendingIndexMessages(ctx, limit, lease, deliver)
}

// On the legacy subject a delivery is retired once JetStream stores it, and the indexer applies
// stored messages concurrently, so the relay asks the outbox to space a resource's rows in the
// claim, which holds across replicas (#776). Request/reply asks for no spacing.
func TestRelay_StoredOnlyAcksAreSpacedInTheClaim(t *testing.T) {
	out := &spacingOutbox{fakeOutbox: &fakeOutbox{pending: []*model.OutboxMessage{outboxMsg(1, ObjectTypeBrief)}}}
	NewRelay(out, &storedOnlyPublisher{}, "Bearer service-token").drain(context.Background())
	require.NotEmpty(t, out.spacings)
	assert.Equal(t, storedOnlySpacing, out.spacings[0])

	plain := &spacingOutbox{fakeOutbox: &fakeOutbox{pending: []*model.OutboxMessage{outboxMsg(1, ObjectTypeBrief)}}}
	NewRelay(plain, &capturingPublisher{}, "Bearer service-token").drain(context.Background())
	assert.Empty(t, plain.spacings, "a publisher that acknowledges once applied is not spaced")

	assert.True(t, (&NATSPublisher{}).AckMeansStoredOnly(), "legacy subject")
	p := &NATSPublisher{}
	WithRequestReply(time.Second)(p)
	assert.False(t, p.AckMeansStoredOnly(), "request/reply replies once applied")
}

// drain runs the stale scan, and before its token check: an idle relay's backlog is stuck too.
func TestRelay_DrainScansForStaleRowsEvenWhenIdle(t *testing.T) {
	buf := captureLogs(t)
	type staleOutbox struct {
		OutboxReader
		*staticStaleScanner
	}
	scanner := &staticStaleScanner{rows: []model.StaleOutboxMessage{
		{ID: 9, ObjectType: "campaign", ObjectID: "c9", CreatedAt: time.Now().Add(-time.Hour)},
	}}
	r := NewRelay(staleOutbox{staticStaleScanner: scanner}, Noop{}, "") // no token: the pass is skipped

	r.drain(context.Background())

	assert.Equal(t, 1, scanner.calls)
	assert.Contains(t, buf.String(), `msg="index outbox rows pending past the stale threshold" count=1`)
}

// The relay scans at most once per staleScanInterval, and only through an outbox that can.
func TestRelay_ScansForStaleRowsOnItsInterval(t *testing.T) {
	_ = captureLogs(t)
	type staleOutbox struct {
		OutboxReader
		*staticStaleScanner
	}
	scanner := &staticStaleScanner{}
	r := &Relay{outbox: staleOutbox{staticStaleScanner: scanner}}
	start := time.Now()

	r.maybeScanStale(context.Background(), start)
	r.maybeScanStale(context.Background(), start.Add(staleScanInterval-time.Second))
	assert.Equal(t, 1, scanner.calls, "a second scan inside the interval")
	r.maybeScanStale(context.Background(), start.Add(staleScanInterval))
	assert.Equal(t, 2, scanner.calls)

	(&Relay{outbox: nil}).maybeScanStale(context.Background(), start) // no scanner: nothing to do
}
