// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	indexerconstants "github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
	"github.com/nats-io/nats.go"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// publishTimeout bounds a single direct publish+flush (Publish). Indexing is best-effort, so a
// slow broker must not hold a request goroutine: the write it follows has already committed.
//
// It is NOT the relay's ACK wait any more (#776). An indexer answering the legacy
// lfx.index.<type> subject on its core subscription replies only after indexing with
// refresh=wait_for (it switches to wait_for whenever a reply subject is present), bounded by its
// OPENSEARCH_TIMEOUT (30s by default) plus its batch wait, so a 3s ACK wait could report a slow
// but SUCCESSFUL delivery as a failure. See RequestWait.
const publishTimeout = 3 * time.Second

// DefaultRequestTimeout is how long a request/reply delivery waits for the indexer's reply when
// INDEXER_REQUEST_TIMEOUT is unset.
//
// It must exceed the indexer's own INDEXER_REQUEST_TIMEOUT: the contract says a producer must
// wait longer than that before treating a missing reply as lost. A shorter wait retries an
// update while the first attempt may still be applying on another indexer replica, and the
// resource's next row (a delete, say) can then land before it, resurrecting an archived
// document. The default covers an indexer at its default settings only; with audit enabled the
// indexer derives a much longer timeout, and INDEXER_REQUEST_TIMEOUT must be raised past it.
const DefaultRequestTimeout = 50 * time.Second

// indexerDefaultRequestTimeout is the indexer's INDEXER_REQUEST_TIMEOUT at its default settings.
// The indexer refuses anything shorter, so a wait at or below it is always too short.
const indexerDefaultRequestTimeout = 48200 * time.Millisecond

// maxRequestTimeout caps the configured wait. The relay's pass and lease grow with it, so an
// absurd value would hold claimed rows for as long.
const maxRequestTimeout = 10 * time.Minute

// connectTimeout bounds the initial dial at startup.
const connectTimeout = 5 * time.Second

// DrainTimeout bounds the shutdown drain. EXPORTED because the container must budget for it
// in ContainerCloseTimeout — Close really does spend this long draining, so a private constant
// would let the shutdown arithmetic silently understate the phase. The nats.go DEFAULT is 30s, which alone exceeds the
// service's entire graceful-shutdown budget (constants.DefaultShutdownTimeout, 25s) — a wedged
// broker would hold Container.Close past the budget and get the pod SIGKILLed mid-shutdown,
// defeating the very budget ContainerCloseTimeout exists to enforce. Indexing is best-effort,
// so a small fixed slice is the right trade: buffered publishes get a chance to flush, and an
// unreachable broker costs 2s of shutdown instead of 30.
const DrainTimeout = 2 * time.Second

// Publisher publishes index documents. Implementations MUST be non-fatal: the database is the
// source of truth, and a failed publish costs discoverability (the Query Service re-indexes on
// the next write), never correctness. It must therefore never fail the caller's operation.
type Publisher interface {
	Publish(ctx context.Context, msg Transaction)
	Close()
}

// Noop is used when NATS is not configured. It keeps every call site unconditional — the
// alternative is a nil check at each publish point, which is exactly where one gets forgotten.
type Noop struct{}

// Publish does nothing.
func (Noop) Publish(context.Context, Transaction) {}

// Close does nothing.
func (Noop) Close() {}

// NATSPublisher publishes over NATS core (not JetStream), which is AT-MOST-ONCE: a dropped
// message is simply lost.
//
// Do NOT read that as self-healing. A resource whose document is dropped is repaired only if
// something writes it AGAIN, and several writes have no successor: archiving a brief is
// terminal, and a created-then-never-edited campaign may never be written again. For those the
// index can stay permanently stale or missing — and because the Query Service serves lists and
// history FROM the index, that is user-visible, not merely a cache miss.
//
// This is a known gap, not a claim of correctness. Closing it properly needs delivery to be
// recoverable independently of the write — a transactional outbox with a relay, or a periodic
// database-to-index reconciliation sweep. Neither belongs behind a Publish() call: bounding the
// flush (see Publish) reduces the window but cannot close the commit-to-publish gap, since the
// process can die between the two no matter how the publish is bounded.
//
// What core NATS DOES buy is that indexing can never fail a write, which is the property this
// service actually depends on (the database is the source of truth).
type NATSPublisher struct {
	conn *nats.Conn

	// perResource serializes publishes for the SAME object id.
	//
	// The indexer does no version comparison — it overwrites the current document with
	// whatever arrives last. Two concurrent writers can commit v2 then v3 and reach Publish in
	// the reverse order, leaving the index holding v2 permanently: a stale document that no
	// later write repairs, because both writers think they succeeded.
	//
	// Holding a per-object lock across marshal+publish+flush keeps same-resource messages in
	// the order their callers reached this point. Different resources never contend.
	//
	// NOTE this orders the PUBLISH, not the commit. Two writers that commit in one order and
	// call Publish in the other are still mis-ordered — closing that needs the outbox pattern
	// (tracked separately). This removes the far more common in-process reordering.
	perResource sync.Map // objectID -> *sync.Mutex

	// requestReply sends PublishRaw to lfx.indexer.index.<type> through the indexer's
	// types.SendIndexRequest. Off, PublishRaw keeps the legacy lfx.index.<type> request. See
	// WithRequestReply.
	requestReply bool
	// requestTimeout is how long PublishRaw waits for the indexer's reply on EITHER subject
	// (see RequestWait); zero means DefaultRequestTimeout. See WithAckTimeout.
	requestTimeout time.Duration
}

// PublisherOption configures a NATSPublisher.
type PublisherOption func(*NATSPublisher)

// WithRequestReply switches the relay's deliveries to the indexer's request/reply subject
// (INDEXER_REQUEST_REPLY). timeout is the per-request wait; zero or negative selects
// DefaultRequestTimeout. The relay sizes its pass and lease from it (see relaySizes).
//
// A wait above maxRequestTimeout is capped, with a warning. A wait at or below the indexer's
// default timeout is kept but warned about: it cannot outlast any indexer.
func WithRequestReply(timeout time.Duration) PublisherOption {
	return func(p *NATSPublisher) {
		p.requestReply = true
		p.requestTimeout = normalizeRequestTimeout(timeout)
	}
}

// WithAckTimeout sets how long a legacy (lfx.index.<type>) delivery waits for the indexer's
// "OK" (INDEXER_REQUEST_TIMEOUT), with the same default, ceiling and warning as
// WithRequestReply. Without it the wait is DefaultRequestTimeout.
//
// The legacy subject replies only after the indexer has indexed with refresh=wait_for, under its
// OPENSEARCH_TIMEOUT (30s by default) plus its batch wait; the indexer's own NATS ack-wait for
// that work defaults to 40.2s. DefaultRequestTimeout (50s) outlasts both, so a reply that is
// slow but successful retires the row instead of leaving it to be re-sent (#776).
func WithAckTimeout(timeout time.Duration) PublisherOption {
	return func(p *NATSPublisher) {
		p.requestTimeout = normalizeRequestTimeout(timeout)
	}
}

// normalizeRequestTimeout applies the default and the ceiling to a configured wait, warning
// when it is capped or cannot outlast the indexer.
func normalizeRequestTimeout(timeout time.Duration) time.Duration {
	switch {
	case timeout <= 0:
		timeout = DefaultRequestTimeout
	case timeout > maxRequestTimeout:
		slog.Warn("indexer request timeout is above the ceiling; capping it",
			"timeout", timeout, "ceiling", maxRequestTimeout)
		timeout = maxRequestTimeout
	case timeout <= indexerDefaultRequestTimeout:
		slog.Warn("indexer request timeout does not outlast the indexer's own; a request still applying will be retried",
			"timeout", timeout, "indexer_default", indexerDefaultRequestTimeout)
	}
	return timeout
}

// RequestWait is the longest one PublishRaw waits for the indexer, on either subject. The relay
// stops starting requests when its pass has less than this left, and sizes its pass and lease
// from it (relaySizes).
func (p *NATSPublisher) RequestWait() time.Duration {
	if p.requestTimeout > 0 {
		return p.requestTimeout
	}
	return DefaultRequestTimeout
}

// resourceLock returns the mutex guarding one object id, creating it on first use.
func (p *NATSPublisher) resourceLock(objectID string) *sync.Mutex {
	m, _ := p.perResource.LoadOrStore(objectID, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// NewNATSPublisher dials url and returns a Publisher.
//
// A dial failure is NOT fatal: it returns a Noop plus the error so the caller can log and boot
// anyway. Campaign dispatch — the thing this service exists to do — does not depend on the
// index, so refusing to start over an unreachable broker would convert a degraded search
// experience into a total outage.
func NewNATSPublisher(url string, opts ...PublisherOption) (Publisher, error) {
	if url == "" {
		return Noop{}, nil
	}
	p := &NATSPublisher{}
	for _, opt := range opts {
		opt(p)
	}
	natsOpts := []nats.Option{
		nats.Timeout(connectTimeout),
		nats.DrainTimeout(DrainTimeout),
		nats.MaxReconnects(-1), // reconnect forever; a broker restart must not permanently mute indexing
		nats.RetryOnFailedConnect(true),
	}
	// No reconnect buffer, on either subject: a request sent while disconnected would otherwise
	// be flushed on reconnect after its wait ran out, when its row may already have been retried,
	// superseded, or followed by the resource's next row, and the stale snapshot would land last
	// (#776). Failing at once leaves the row pending for the backoff. Nothing in production
	// calls Publish, the only caller that buffering helped.
	natsOpts = append(natsOpts, nats.ReconnectBufSize(-1))
	conn, err := nats.Connect(url, natsOpts...)
	if err != nil {
		// Redact the URL in BOTH halves. Redacting only our own prefix is not enough: %w
		// renders nats.go's error, and its URL-parse failures embed the ORIGINAL string —
		// so a malformed credential-bearing NATS_URL would print "nats://***@host" and the
		// raw "user:pass@host" in the same log line. The wrapped error is flattened to text
		// so the credential cannot survive anywhere in the chain.
		return Noop{}, fmt.Errorf("connect to nats at %s: %s", redactURL(url), scrubURL(err.Error(), url))
	}
	p.conn = conn
	return p, nil
}

// Conn returns the publisher's NATS connection, for the request/reply lookups other packages
// make on the same broker (internal/infrastructure/accesscheck). Closing the publisher closes it.
// With request/reply on it has no reconnect buffer, so those lookups also fail at once while it
// is reconnecting.
func (p *NATSPublisher) Conn() *nats.Conn {
	return p.conn
}

// Publish sends one index document. It never returns an error by design — see Publisher.
func (p *NATSPublisher) Publish(ctx context.Context, msg Transaction) {
	subject := Subject(msg.ObjectType())
	if id := msg.objectID(); id != "" {
		lock := p.resourceLock(id)
		lock.Lock()
		defer lock.Unlock()
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		// Near-impossible for this struct, but do not swallow it: a silent marshal failure
		// would make the resource permanently invisible to search with no signal.
		slog.ErrorContext(ctx, "failed to marshal index document (resource will not be indexed)",
			"subject", subject, "object_id", msg.objectID(), "error", err)
		return
	}
	if err := p.conn.Publish(subject, payload); err != nil {
		slog.WarnContext(ctx, "failed to publish index document (resource may not appear in search until its next write)",
			"subject", subject, "object_id", msg.objectID(), "error", err)
		return
	}
	// Flush with a bound so a wedged broker cannot hold the caller. Publish() alone only
	// buffers, so without this a message can be silently discarded on a later connection drop.
	//
	// The bound is the SMALLER of publishTimeout and whatever the caller's context still
	// allows. That matters during shutdown: the orchestrator's grace window is sized as
	// persistResultTimeout + jobFinalizeTimeout + 1s and does NOT budget for a flush between
	// them, so a flat 3s wait per publish could push a run past the grace period and race the
	// pool close. Honouring the caller's deadline keeps a best-effort convenience from
	// consuming a budget reserved for writes that actually matter.
	flushWait := flushBudget(ctx)
	if flushWait <= 0 {
		// No budget left: the publish is buffered and the connection drain on shutdown is
		// its remaining chance to land. Not an error — indexing is best-effort by contract.
		return
	}
	if err := p.conn.FlushTimeout(flushWait); err != nil {
		slog.WarnContext(ctx, "index document published but not flushed (delivery unconfirmed)",
			"subject", subject, "object_id", msg.objectID(), "error", err)
	}
}

// PublishRaw publishes an already-marshalled payload. Used by the relay, which must NOT
// re-marshal: the payload was fixed when the outbox row was written, so re-deriving it would
// let a later contract change alter the meaning of a message enqueued under the old one.
//
// Unlike Publish it RETURNS an error — the relay needs to know whether to retire the row.
// It takes the same per-object lock, so a replayed message cannot interleave with a live one
// for the same resource.
//
// objectType comes from the outbox ROW, never the payload (objectType is not serialized). With
// request/reply on (WithRequestReply) the message goes to lfx.indexer.index.<type> and an
// "ERROR: rejected" reply returns model.ErrIndexMessageRejected; otherwise it goes to
// lfx.index.<type> and every non-OK reply is a plain failure, exactly as before.
func (p *NATSPublisher) PublishRaw(ctx context.Context, objectType, objectID string, payload []byte) error {
	// Check the context FIRST. Publish only buffers, so a context that has already ended cannot
	// produce a confirmed delivery — reporting success would let the relay retire the outbox row
	// for a message that may never have reached the wire, reopening the loss window the outbox
	// exists to close. Checked here rather than beside the flush for two reasons: there is no
	// point taking a per-object lock we cannot use, and flushBudget only consults the DEADLINE,
	// so a context cancelled without one would otherwise report a full budget and flush anyway.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("indexer: context ended before publish: %w", err)
	}
	if p.conn == nil {
		return errNoConnection
	}
	// Lock on the OBJECT id, not the subject: locking the subject would serialize every
	// resource of that type against each other, which is both slower and unnecessary — only
	// same-resource ordering matters.
	if objectID != "" {
		lock := p.resourceLock(objectID)
		lock.Lock()
		defer lock.Unlock()
	}
	if p.requestReply {
		return p.sendIndexRequest(ctx, objectType, payload, p.requestTimeout, false)
	}
	subject := Subject(objectType)
	// REQUEST, not Publish. A flush only confirms the bytes reached the broker — it says nothing
	// about whether the indexer ACCEPTED them. The indexer replies "OK" on success and
	// "ERROR: ..." on any envelope/config/data rejection (verified in lfx-v2-indexer-service:
	// IndexingMessageHandler.HandleWithReply), and it subscribes to lfx.index.* WITH reply
	// support. Treating a flush as success therefore retired outbox rows for messages that were
	// rejected outright, which is the same silent-drop this table exists to prevent — only
	// harder to notice, because everything looks delivered. Since the indexer moved lfx.index.>
	// onto its index-events JetStream stream, the reply is that stream's PubAck instead, which
	// counts as delivered too (see isIndexStreamPubAck).
	//
	// The wait is RequestWait, not the 3s flush bound: an indexer answering on its core
	// subscription replies only after indexing with refresh=wait_for, so a short wait turned
	// slow successes into failures (#776). A PubAck arrives in milliseconds either way. Like the
	// request/reply path, a request is started only when the caller's deadline leaves the whole
	// wait; the relay's start budget reserves it.
	wait := p.RequestWait()
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < wait {
		return fmt.Errorf("indexer: %s not sent: %w", subject, errNoRequestBudget)
	}
	// RequestWithContext, not Request: the duration-only form cannot be INTERRUPTED. At shutdown
	// Relay.Stop returns after relayStopTimeout (250ms) while an in-flight Request would keep
	// running for its full wait. The pgxpool.Close that follows then blocks on that connection,
	// overrunning the composed shutdown bound.
	//
	// The deadline is a CHILD of ctx, so whichever ends first wins: the relay's cancellation on
	// shutdown, or the wait.
	reqCtx, cancelReq := context.WithTimeout(ctx, wait)
	defer cancelReq()
	reply, err := p.conn.RequestWithContext(reqCtx, subject, payload)
	if err != nil {
		// Includes nats.ErrNoResponders (no indexer running) and a timeout waiting for the ACK.
		// Both leave the row PENDING, which is correct: nothing confirmed the message landed.
		// A wait that ran out on its own is named (model.ErrIndexAckTimeout): the indexer may
		// have applied the message, and the outbox log says so.
		if ackTimedOut(ctx, err) {
			return fmt.Errorf("indexer: %s not acknowledged: %w after %s: %w", subject, model.ErrIndexAckTimeout, wait, err)
		}
		// A request cut short by the caller (the relay's shutdown) or by its connection closing
		// may already have been stored for the indexer, which applies it later. Like
		// sendIndexRequest, report it as model.ErrIndexDeliveryAbandoned so the outbox keeps the
		// row's lease: until the lease expires the row still blocks its resource and is not
		// superseded past, so the resource's next row cannot be sent ahead of it (#776).
		if ctx.Err() != nil || errors.Is(err, nats.ErrConnectionClosed) {
			return fmt.Errorf("indexer: %s %w: %w", subject, model.ErrIndexDeliveryAbandoned, err)
		}
		return fmt.Errorf("indexer: %s not acknowledged: %w", subject, err)
	}
	body := strings.TrimSpace(string(reply.Data))
	if body == ackOK || isIndexStreamPubAck(reply.Data) {
		return nil
	}
	// The indexer received it and REFUSED it, or JetStream refused to store it. Retrying
	// verbatim will fail identically, but the row must not be retired as delivered — the
	// outbox writes the reason onto the row so a persistent rejection is visible.
	return fmt.Errorf("indexer: %s rejected the message: %s", subject, truncateReply(body))
}

// jsPubAck is the reply JetStream sends a publisher whose subject a stream captures: the stream
// and sequence that stored it, or an API error.
type jsPubAck struct {
	Stream string `json:"stream"`
	Seq    uint64 `json:"seq"`
	Error  *struct {
		Code        int    `json:"code"`
		Description string `json:"description"`
	} `json:"error,omitempty"`
}

// isIndexStreamPubAck reports whether reply is JetStream's acknowledgement that the indexer's
// index-events stream stored the message (#776).
//
// The deployed indexer consumes lfx.index.> ONLY through its index-events stream (a durable
// JetStream consumer, MaxDeliver 5); the core queue subscription that answered "OK" is a
// compatibility helper it no longer starts. A request on that subject is therefore answered by
// the JetStream server with a PubAck, never by the indexer: "JetStream capture returns a broker
// persistence PubAck, not the indexer's processing result" (lfx-v2-indexer-service,
// .claude/skills/indexer-service-dev/references/nats-messaging.md). Treating anything but "OK"
// as a failure left EVERY legacy row pending: each retry was stored and applied again (the
// hourly `created` re-sends seen in prod), and the resource's later rows, deletes included, were
// never sent. A stored message is what this path can confirm, which is what the cutover notes
// already assumed ("a row counts as published once JetStream stores it").
//
// Only a PubAck from the indexer's own stream counts: another stream capturing the subject
// would store the message where the indexer never reads it. A PubAck carrying an error (the
// stream refused it) is not an acknowledgement.
func isIndexStreamPubAck(reply []byte) bool {
	var ack jsPubAck
	if err := json.Unmarshal(reply, &ack); err != nil {
		return false
	}
	return ack.Error == nil && ack.Stream == indexerconstants.StreamNameIndexEvents && ack.Seq > 0
}

// sendIndexRequest delivers one stamped payload through the indexer's reference helper, which
// owns the subject and the reply classification. The caller holds the per-object lock.
//
// The helper marshals a typed types.IndexRequest, so the stored payload is decoded into one
// first; decodeIndexRequest keeps every number's literal, so the request carries the row as
// written.
//
// ctx must leave a whole wait, checked here rather than only where the relay starts the row:
// the project UID lookup and the per-object lock run in between. A request ctx cuts short, or
// whose connection closes mid-wait, is reported as model.ErrIndexDeliveryAbandoned, because the
// indexer may still apply it. So is no reply within a wait shorter than requestTimeout (an X-Sync
// request's): the indexer has not given up on it yet.
//
// sync asks the indexer to refresh before replying. It is set on the request, never stored in
// the payload: the legacy subject rejects the field.
func (p *NATSPublisher) sendIndexRequest(ctx context.Context, objectType string, payload []byte, wait time.Duration, sync bool) error {
	subject := RequestSubject(objectType)
	req, err := decodeIndexRequest(payload)
	if err != nil {
		return fmt.Errorf("indexer: decode outbox payload for %s: %w", subject, err)
	}
	req.Sync = sync
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < wait {
		return fmt.Errorf("indexer: %s not sent: %w", subject, errNoRequestBudget)
	}
	outcome, err := types.SendIndexRequest(ctx, p.conn, objectType, req, wait)
	switch outcome {
	case types.Success:
		return nil
	case types.Drop:
		return fmt.Errorf("indexer: %s rejected the message: %w: %s", subject, model.ErrIndexMessageRejected, truncateReply(errText(err)))
	case types.Retry:
		cutShort := wait < p.requestTimeout && errors.Is(err, context.DeadlineExceeded)
		if ctx.Err() != nil || errors.Is(err, nats.ErrConnectionClosed) || cutShort {
			return fmt.Errorf("indexer: %s %w: %w", subject, model.ErrIndexDeliveryAbandoned, err)
		}
		// Transient, unexpected, no reply within a full wait, no responders: the result is
		// unknown, so the row stays pending and the existing backoff retries it. Replays converge.
		if ackTimedOut(ctx, err) {
			return fmt.Errorf("indexer: %s not acknowledged: %w after %s: %w", subject, model.ErrIndexAckTimeout, wait, err)
		}
		return fmt.Errorf("indexer: %s not acknowledged: %w", subject, err)
	default:
		// An outcome this service does not know is never treated as delivered or dropped.
		return fmt.Errorf("indexer: %s returned unknown outcome %s: %w", subject, outcome, err)
	}
}

// AckMeansStoredOnly reports whether a successful PublishRaw may mean only that JetStream stored
// the message (the legacy subject's PubAck) rather than that the indexer applied it. The relay
// then has the outbox space a resource's rows in its claim, across every pod (see
// Relay.drainOnce and storedOnlySpacing).
func (p *NATSPublisher) AckMeansStoredOnly() bool { return !p.requestReply }

// RequestReplyEnabled reports whether deliveries use the indexer's request/reply subject, the
// only one that replies when a document is applied.
func (p *NATSPublisher) RequestReplyEnabled() bool { return p.requestReply && p.conn != nil }

// SendIndexRequestWithin delivers one stamped payload over request/reply with a caller-chosen
// wait, at most the configured request timeout, and sync on the request. The relay uses it for
// a sync_requested row with the full wait; an X-Sync request uses it with what is left of its
// own. It takes the per-object lock like PublishRaw and classifies the reply the same way.
func (p *NATSPublisher) SendIndexRequestWithin(ctx context.Context, objectType, objectID string, payload []byte, wait time.Duration, sync bool) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("indexer: context ended before publish: %w", err)
	}
	if p.conn == nil {
		return errNoConnection
	}
	if !p.requestReply {
		return errRequestReplyOff
	}
	if objectID != "" {
		lock := p.resourceLock(objectID)
		lock.Lock()
		defer lock.Unlock()
	}
	return p.sendIndexRequest(ctx, objectType, payload, min(wait, p.requestTimeout), sync)
}

// decodeIndexRequest decodes a stamped outbox payload into the helper's request type.
// UseNumber keeps numbers inside the `any`-typed data as their literal text; a plain decode would
// turn them into float64 and re-encode large or precise values differently.
func decodeIndexRequest(payload []byte) (types.IndexRequest, error) {
	var req types.IndexRequest
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil {
		return types.IndexRequest{}, err
	}
	return req, nil
}

// ackTimedOut reports whether a request failed because its own wait ran out, rather than the
// caller's context ending, the connection failing or no indexer listening.
func ackTimedOut(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, nats.ErrTimeout)
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// ackOK is the indexer's success reply. Anything else — notably its "ERROR: ..." form — means
// the message was received and REJECTED.
const ackOK = "OK"

// maxReplyLen bounds how much of a rejection reply is echoed into an error, so a verbose
// upstream message cannot bloat the outbox row it gets recorded on.
const maxReplyLen = 200

func truncateReply(s string) string {
	r := []rune(s)
	if len(r) <= maxReplyLen {
		return s
	}
	return string(r[:maxReplyLen]) + "…"
}

// PublishRaw on a Noop reports FAILURE. Nothing was sent, so reporting success would let the
// relay retire the row as delivered — and a pod started with indexing disabled or misconfigured
// would then silently drain every pending message, permanently defeating outbox recovery for
// messages that were never published at all.
//
// Leaving them pending is the correct outcome: a later process with a working publisher drains
// them. The relay records the failure rather than spinning silently.
func (Noop) PublishRaw(context.Context, string, string, []byte) error { return errNoConnection }

// RequestWait is zero: a Noop fails at once, so the relay needs to reserve nothing for it.
func (Noop) RequestWait() time.Duration { return 0 }

// errNoRequestBudget means the caller's deadline left less than one wait, so nothing was sent.
var errNoRequestBudget = errors.New("less than one request wait left in the pass")

// errNoConnection is returned by PublishRaw when the publisher has no connection, so the relay
// leaves the row pending rather than retiring an undelivered message.
var errNoConnection = errors.New("indexer: no NATS connection")

// errRequestReplyOff is returned by SendIndexRequestWithin when deliveries use the legacy
// subject, which sends no completion signal and rejects a sync field.
var errRequestReplyOff = errors.New("indexer: request/reply is off")

// Close drains and closes the connection.
func (p *NATSPublisher) Close() {
	if p.conn == nil {
		return
	}
	// Drain rather than Close so buffered publishes are flushed on shutdown.
	if err := p.conn.Drain(); err != nil {
		slog.Warn("failed to drain nats connection", "error", err)
	}
}

// flushBudget returns how long Publish may wait for a flush: the SMALLER of publishTimeout
// and whatever the caller's context still allows (publishTimeout when it has no deadline).
// Extracted so the bound is directly testable — asserting it via wall-clock timing against a
// broker is unreliable, since an unreachable broker fails fast and would make such a test pass
// even with the bound removed.
func flushBudget(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return publishTimeout
	}
	if remaining := time.Until(deadline); remaining < publishTimeout {
		return remaining
	}
	return publishTimeout
}

// scrubURL removes every occurrence of a credential-bearing URL from arbitrary error text,
// replacing it with the redacted form. Used on wrapped dependency errors, whose wording is not
// ours to control and which are known to embed the input verbatim.
//
// It replaces the RAW url first, then the userinfo alone — a parse error may quote a normalised
// or partial form of the input, so matching the full string alone is not sufficient. A
// comma-separated server list is scrubbed entry by entry (see below).
func scrubURL(text, rawURL string) string {
	if rawURL == "" {
		return text
	}
	// NATS accepts a COMMA-SEPARATED server list, and nats.go's parse error quotes only the
	// offending entry. Scrubbing the list as one string matched nothing, so that entry's
	// credential reached the log verbatim — scrub each entry independently.
	if strings.Contains(rawURL, ",") {
		for _, entry := range strings.Split(rawURL, ",") {
			if entry = strings.TrimSpace(entry); entry != "" {
				text = scrubURL(text, entry)
			}
		}
		return text
	}
	safe := redactURL(rawURL)
	text = strings.ReplaceAll(text, rawURL, safe)
	// Also catch the bare userinfo, which survives when the error quotes a rewritten URL.
	if at := strings.LastIndexByte(rawURL, '@'); at >= 0 {
		if scheme := strings.Index(rawURL, "://"); scheme >= 0 && scheme+3 <= at {
			if creds := rawURL[scheme+3 : at]; creds != "" {
				text = strings.ReplaceAll(text, creds+"@", "***@")
			}
		}
	}
	return text
}

// redactURL strips any credentials from a NATS URL before it reaches a log line. A NATS URL
// may carry user:pass (nats://user:pass@host:4222), and the dial error this is used in is
// logged at startup — so without this the broker password lands in the pod logs.
func redactURL(url string) string {
	at := strings.LastIndexByte(url, '@')
	if at < 0 {
		return url
	}
	if scheme := strings.Index(url, "://"); scheme >= 0 && scheme+3 <= at {
		return url[:scheme+3] + "***@" + url[at+1:]
	}
	return "***@" + url[at+1:]
}
