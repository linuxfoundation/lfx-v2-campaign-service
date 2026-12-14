// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/accesscheck"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// OutboxReader is the outbox slice the relay needs. An interface so the relay is testable
// without a database.
//
// ONE method, not a read/mark/record triple. The claim, the publish and the retire have to
// happen under the same row locks — a relay that read rows, published, then marked them in
// separate calls let every replica load the SAME batch, so a slow pod could publish an earlier
// `updated` after a faster one had already published the later `deleted`. Handing the publish
// down as a callback is what keeps the lock held across it.
type OutboxReader interface {
	// DrainPendingIndexMessages claims a batch under lease (never less than the outbox's own
	// floor), calls deliver for each message, and retires only what deliver confirms. A deliver
	// error leaves that row pending for a later pass, except a rejection, which moves the row to
	// failed. It reports how many rows were published and how many were moved to failed.
	DrainPendingIndexMessages(ctx context.Context, limit int, lease time.Duration, deliver func(context.Context, *model.OutboxMessage) error) (published, rejected int, err error)
	// PrunePublishedIndexMessages deletes PUBLISHED rows past the retention window. Pending
	// rows are undelivered work and are never eligible, however old.
	PrunePublishedIndexMessages(ctx context.Context, olderThan time.Duration, limit int) (int64, error)
}

// RawPublisher publishes an already-marshalled payload for an object type. The relay must NOT
// re-derive it from the resource: the payload was fixed when the row was written, and
// re-deriving it would let a later contract change alter the meaning of a message enqueued
// under the old one. (Request/reply decodes the payload into the indexer's request type and
// re-encodes it; that keeps every field the stored shapes carry, but not fields the type does
// not model.)
type RawPublisher interface {
	PublishRaw(ctx context.Context, objectType, objectID string, payload []byte) error
	// RequestWait is the longest one PublishRaw can wait for the indexer.
	RequestWait() time.Duration
}

// StoredOnlyAcker is a publisher whose successful delivery may mean only that the message was
// stored for the indexer, not that the indexer applied it. NATSPublisher implements it.
type StoredOnlyAcker interface {
	AckMeansStoredOnly() bool
}

// SpacedOutbox is an outbox that can space a resource's deliveries in its claim. postgres.OutboxRepo
// implements it.
type SpacedOutbox interface {
	// DrainPendingIndexMessagesSpaced is DrainPendingIndexMessages, claiming a row only when no
	// row for its resource was published within spacing, by any pod.
	DrainPendingIndexMessagesSpaced(ctx context.Context, limit int, lease, spacing time.Duration, deliver func(context.Context, *model.OutboxMessage) error) (published, rejected int, err error)
}

// storedOnlySpacing is the least time between two stored-only deliveries for one resource. The
// indexer's stream consumer NAKs a failed message and redelivers it with delays of 1, 2, 4 and
// 8s (MaxDeliver 5), about 15s before processing time; 30s covers that window with room for
// processing. It narrows the reorder window rather than closing it: a redelivery whose
// processing runs past it can still land after the next row. Request/reply closes it.
const storedOnlySpacing = 30 * time.Second

// StaleIndexScanner lists pending outbox rows older than a threshold. postgres.OutboxRepo
// implements it; the relay checks for it rather than widening OutboxReader, so a test outbox
// needs nothing new.
type StaleIndexScanner interface {
	// StalePendingIndexMessages returns up to limit+1 pending rows queued more than olderThan
	// ago, oldest first; limit <= 0 uses the outbox's default.
	StalePendingIndexMessages(ctx context.Context, olderThan time.Duration, limit int) ([]model.StaleOutboxMessage, error)
}

// staleIndexAge is how long a row may stay pending before the stale scan reports it. A healthy
// relay delivers a row within a pass or two (15s apart); ten minutes is past the backoff of
// every retry up to the ninth (2^attempts seconds), so a row still pending is stuck, not slow.
const staleIndexAge = 10 * time.Minute

// staleScanInterval is how often the relay runs the stale scan: the cadence of the stuck
// dispatch-claim sweep (internal/container), so the two diagnostics read alike.
const staleScanInterval = 5 * time.Minute

// staleScanTimeout bounds one stale scan, which runs on the relay's goroutine.
const staleScanTimeout = 5 * time.Second

// staleScanLimit bounds one scan; maxStaleDetailLogs bounds its per-row lines.
const (
	staleScanLimit     = 100
	maxStaleDetailLogs = 10
)

// IndexRequester is a publisher that can deliver over request/reply with a caller-chosen wait
// and sync flag. NATSPublisher implements it; the relay checks for it rather than widening
// RawPublisher, so a publisher without request/reply needs nothing new.
type IndexRequester interface {
	// RequestReplyEnabled reports whether deliveries use the request/reply subject.
	RequestReplyEnabled() bool
	// SendIndexRequestWithin delivers one stamped payload, waiting at most wait for the reply.
	SendIndexRequestWithin(ctx context.Context, objectType, objectID string, payload []byte, wait time.Duration, sync bool) error
}

// ProjectUIDResolver resolves a project slug to its UID (lfx-v2-project-service's
// lfx.projects-api.slug_to_uid). accesscheck.Checker satisfies it.
type ProjectUIDResolver interface {
	ProjectUID(ctx context.Context, slug string) (string, error)
}

// projectUIDCacheTTL bounds how long a resolved UID is reused. A project's UID never changes,
// but its slug can be reassigned, and a message published from a stale entry is RETIRED, so
// expiry cannot repair it. The TTL is therefore about one pass: a backlog still costs one
// lookup per slug per pass, while a reassignment is picked up within seconds.
const projectUIDCacheTTL = 30 * time.Second

// projectUIDFailureTTL is how long a FAILED lookup is remembered. Every row of a project whose
// lookup just failed would otherwise repeat it, each costing up to the resolver's own timeout,
// and a few such rows would use up the whole pass. Short, so a transient outage is retried on
// the next pass or two.
const projectUIDFailureTTL = 30 * time.Second

// relayInterval is how often the relay drains the outbox. Frequent enough that a dropped
// publish is repaired in seconds rather than at the next write, cheap enough that the partial
// index makes an empty pass nearly free.
const relayInterval = 15 * time.Second

// relayPassTimeout bounds one drain whose publisher waits no longer than a direct publish (a
// Noop; before #776 also the legacy subject) so a slow broker or database cannot wedge the
// goroutine. The postgres package mirrors it as relayPassBudget, the pass its floor lease
// covers; change the two together.
const relayPassTimeout = 30 * time.Second

// relayLease is that drain's claim lease, the postgres package's floor (leaseDuration).
const relayLease = 60 * time.Second

// requestStartWindow is how long a request/reply pass keeps starting requests: the pass is one
// request wait longer, so the last request started is waited out.
const requestStartWindow = 70 * time.Second

// relayLeaseMargin is how far a request/reply claim's lease outlasts the pass: room for the
// settle after the last delivery (5s in the postgres package) and for clock skew between pods.
// Because the pass ends at least one wait after the last request starts, a lease kept by an
// abandoned request also outlasts the indexer's own timeout for it.
const relayLeaseMargin = 60 * time.Second

// relaySizes sizes a pass and its claim lease for a request wait. A wait no longer than a
// direct publish's (a Noop, or no publisher) keeps the sizes the relay used before
// request/reply; a real wait grows both with it. Since #776 that includes the legacy subject,
// whose ACK wait is RequestWait rather than the 3s flush bound.
func relaySizes(wait time.Duration) (pass, lease time.Duration) {
	if wait <= publishTimeout {
		return relayPassTimeout, relayLease
	}
	pass = wait + requestStartWindow
	return pass, pass + relayLeaseMargin
}

// Relay drains the index outbox, publishing rows that the direct publish did not deliver.
//
// This is what makes indexing RECOVERABLE rather than best-effort: the outbox row co-commits
// with its resource, so a process that dies between commit and publish leaves the row behind
// and the relay picks it up. Without it a dropped message is simply lost — terminal writes like
// archiving a brief have no "next write" to repair the index.
type Relay struct {
	outbox OutboxReader
	pub    RawPublisher
	// authorization is the SERVICE credential injected at publish time. Outbox rows
	// deliberately store no token: the table is JSONB retained for audit with no pruning, so a
	// per-request JWT written there would persist as a live credential indefinitely.
	authorization string

	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
	// warnOnce keeps the missing-credential warning to a single line rather than one per pass.
	warnOnce sync.Once

	// projects, when set, keys each message's FGA checks on the project UID (#590). See
	// WithProjectUIDResolver.
	projects ProjectUIDResolver
	uidMu    sync.Mutex
	uidCache map[string]cachedUID

	// passTimeout and lease are sized from the publisher's request wait; fields so a test can
	// shorten them.
	passTimeout time.Duration
	lease       time.Duration

	// syncWait bounds an X-Sync request's wait (see WithSyncWait).
	syncWait time.Duration
	// syncBudget bounds an X-Sync write from its start to its answer: constants.MaxIndexerSyncWait,
	// a field so a test can shorten it.
	syncBudget time.Duration

	// lastStaleScan is when the stale scan last ran. Only the relay's own goroutine (drain)
	// reads or writes it.
	lastStaleScan time.Time
}

type cachedUID struct {
	uid     string
	err     error
	expires time.Time
}

// NewRelay constructs a Relay. authorization is the service credential stamped onto every
// replayed message; the indexer REQUIRES a non-empty authorization header and drops messages
// without one.
func NewRelay(outbox OutboxReader, pub RawPublisher, authorization string) *Relay {
	var wait time.Duration
	if pub != nil {
		wait = pub.RequestWait()
	}
	pass, lease := relaySizes(wait)
	return &Relay{outbox: outbox, pub: pub, authorization: authorization, passTimeout: pass, lease: lease,
		syncBudget: constants.MaxIndexerSyncWait}
}

// WithProjectUIDResolver makes the relay key every message's FGA checks on the project UID
// rather than the slug the outbox row was written with (#590).
//
// OpenFGA keys projects by UID, so a document whose access_check_object is `project:<slug>`
// matches no campaign_manager tuple and the Query Service filters it out for every reader. The
// gateway resolves the slug before its own openfga_check for the same reason (ruleset.yaml,
// project_slug_resolver_contextualizer). Resolving HERE, at publish time, rather than when the
// row is written means rows already pending (every row in an environment whose relay has been
// idle) are published correctly without being rewritten.
//
// access_check_object and history_check_object become `project:<uid>`. parent_refs carries
// BOTH `project:<uid>` and `project:<slug>`, so a reader filtering by either parent finds the
// document. A failed lookup fails the delivery, which leaves the row pending for a later pass:
// publishing it slug-keyed would index a document nobody can read. The exception is a slug the
// project service DEFINITELY does not know (accesscheck.ErrProjectNotFound): that will not
// change on retry, and a row held pending forever would also hold every later row for the
// same resource (the claim is per-resource ordered), including the delete that removes it from
// search. Such a message is published as written: slug-keyed, readable by nobody, which fails
// closed. A DELETE is never held on the lookup: the indexer removes by object id, so its FGA
// fields decide nothing. The stored
// row is never changed. A nil resolver leaves messages as written.
//
// Accepted risk: the slug is resolved when the row is PUBLISHED, so if a slug moved to another
// project between the write and the publish, the document is keyed on the new project. That
// is no wider than the REST path, where the gateway resolves the path slug at request time
// and the service reads rows by the stored slug; the document is corrected by its next write.
func (r *Relay) WithProjectUIDResolver(res ProjectUIDResolver) *Relay {
	r.projects = res
	r.uidCache = map[string]cachedUID{}
	return r
}

// ResolvesProjectUID reports whether a project resolver is configured.
func (r *Relay) ResolvesProjectUID() bool { return r.projects != nil }

// projectUID resolves slug through the resolver, reusing a recent answer (or a recent failure).
func (r *Relay) projectUID(ctx context.Context, slug string) (string, error) {
	now := time.Now()
	r.uidMu.Lock()
	if c, ok := r.uidCache[slug]; ok && now.Before(c.expires) {
		r.uidMu.Unlock()
		return c.uid, c.err
	}
	r.uidMu.Unlock()
	uid, err := r.projects.ProjectUID(ctx, slug)
	if err == nil && !isUUID(uid) {
		// The resolver contract does not promise a UUID. Publishing `project:` or another
		// string would key the document on an object nobody (or the wrong project) holds.
		err = fmt.Errorf("resolver returned %q, not a UID", uid)
	}
	if err != nil {
		err = fmt.Errorf("indexer: resolve project %q to its UID: %w", slug, err)
		r.uidMu.Lock()
		r.uidCache[slug] = cachedUID{err: err, expires: now.Add(projectUIDFailureTTL)}
		r.uidMu.Unlock()
		return "", err
	}
	r.uidMu.Lock()
	r.uidCache[slug] = cachedUID{uid: uid, expires: now.Add(projectUIDCacheTTL)}
	r.uidMu.Unlock()
	return uid, nil
}

// keyOnProjectUID rewrites the FGA fields of a decoded message's indexing_config from
// `project:<slug>` to `project:<uid>` (see WithProjectUIDResolver). A message already keyed on
// a UID, or with no project-scoped access object, is left alone. Unknown indexing_config
// fields survive unchanged.
func (r *Relay) keyOnProjectUID(ctx context.Context, msg map[string]json.RawMessage) error {
	raw, ok := msg["indexing_config"]
	if !ok {
		return nil
	}
	var action string
	if a, ok := msg["action"]; ok && json.Unmarshal(a, &action) == nil && action == ActionDeleted {
		return nil
	}
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return fmt.Errorf("indexer: unparseable indexing_config: %w", err)
	}
	var access string
	if err := json.Unmarshal(cfg["access_check_object"], &access); err != nil {
		return nil
	}
	slug, ok := strings.CutPrefix(access, "project:")
	if !ok || slug == "" || isUUID(slug) {
		return nil
	}
	uid, err := r.projectUID(ctx, slug)
	if errors.Is(err, accesscheck.ErrProjectNotFound) {
		slog.WarnContext(ctx, "index relay: project slug resolves to no project; publishing the message slug-keyed (readable by nobody)",
			"project_id", slug)
		return nil
	}
	if err != nil {
		return err
	}
	object := "project:" + uid
	var parents []string
	if pr, ok := cfg["parent_refs"]; ok {
		_ = json.Unmarshal(pr, &parents)
	}
	refs := []string{object}
	for _, p := range parents {
		if p != object {
			refs = append(refs, p)
		}
	}
	if !slices.Contains(refs, access) {
		refs = append(refs, access)
	}
	for key, value := range map[string]any{
		"access_check_object":  object,
		"history_check_object": object,
		"parent_refs":          refs,
	} {
		encoded, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("indexer: encode %s: %w", key, err)
		}
		cfg[key] = encoded
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("indexer: encode indexing_config: %w", err)
	}
	msg["indexing_config"] = encoded
	return nil
}

func isUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil && len(s) == 36
}

// Start begins draining in the background. Safe to call once; Stop ends it.
func (r *Relay) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.done = make(chan struct{})
	go func() {
		defer close(r.done)
		ticker := time.NewTicker(relayInterval)
		defer ticker.Stop()
		// Drain once at startup: the most likely reason rows are pending is that THIS pod's
		// predecessor died between a commit and its publish.
		r.drain(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.drain(ctx)
			}
		}
	}()
}

// Stop ends the relay and waits for the in-flight pass, bounded by wait.
//
// Bounded because this runs during shutdown: a slow broker must not hold the pod past its
// termination budget. An abandoned pass is safe — unpublished rows stay pending and the next
// process drains them, which is the entire point of the table.
func (r *Relay) Stop(wait time.Duration) {
	r.once.Do(func() {
		if r.cancel == nil {
			return
		}
		r.cancel()
		select {
		case <-r.done:
		case <-time.After(wait):
			slog.Warn("index relay did not stop promptly; abandoning the pass (rows stay pending)")
		}
	})
}

// warnNoToken logs the missing-credential condition ONCE. Every pass would otherwise log it, and
// a message repeated every 15s trains operators to ignore it.
func (r *Relay) warnNoToken() {
	r.warnOnce.Do(func() {
		slog.Warn("index relay is idle: no service credential configured (set INDEXER_SERVICE_TOKEN). " +
			"Outbox rows stay PENDING and will be published once it is set — nothing is lost.")
	})
}

// stamp injects the service credential into a stored payload. The stored message deliberately
// carries no authorization (see Relay.authorization), and the indexer drops any message whose
// header is missing or empty. With a project resolver configured it also keys the message's FGA
// checks on the project UID (see WithProjectUIDResolver).
func (r *Relay) stamp(ctx context.Context, payload []byte) ([]byte, error) {
	// Decode into a MAP, not a Transaction. objectType is unexported and never serialized (the
	// indexer derives it from the subject), so a Transaction round-trip silently loses it — and
	// anything later reading ObjectType() off the result would route to "lfx.index.". The relay
	// routes from the outbox ROW instead, and a map keeps every other field byte-identical
	// including any the struct does not model.
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(payload, &msg); err != nil {
		return nil, fmt.Errorf("indexer: unparseable outbox payload: %w", err)
	}
	headers := map[string]string{}
	if raw, ok := msg["headers"]; ok {
		// A malformed headers value is not fatal: replace it rather than dropping the message.
		_ = json.Unmarshal(raw, &headers)
	}
	headers[authorizationHeader] = r.authorization
	encoded, err := json.Marshal(headers)
	if err != nil {
		return nil, fmt.Errorf("indexer: encode outbox headers: %w", err)
	}
	msg["headers"] = encoded
	if r.projects != nil {
		if err := r.keyOnProjectUID(ctx, msg); err != nil {
			return nil, err
		}
	}
	return json.Marshal(msg)
}

// drain publishes one batch of pending messages.
//
// The publish runs INSIDE the outbox's claim transaction (as the deliver callback), so the row
// locks are held across it and no other replica can process the same rows. That is what makes
// per-object ordering hold across replicas: the publisher's per-object lock is process-local and
// could never have provided it. An X-Sync request sending its own rows (WaitForIndex) claims
// through the same query, so it is held to the same order.
func (r *Relay) drain(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, r.passTimeout)
	defer cancel()

	// Before the token check: rows piling up behind an idle relay are stuck too.
	r.maybeScanStale(ctx, time.Now())

	// Without a service credential every message would be REJECTED by the indexer for an empty
	// authorization header — but NATS would accept the publish, so the row would be retired as
	// delivered and the recovery this table exists for would be permanently lost. Skip the pass
	// instead: rows stay pending until the token is configured.
	if strings.TrimSpace(r.authorization) == "" {
		r.warnNoToken()
		return
	}

	// start ends one request wait before the pass does. Claims and request STARTS run under it,
	// so the pass never begins a request it would abandon on its own deadline: an abandoned
	// request may still be applied by the indexer, and the resource's next row could then land
	// before it. Rows claimed but not started keep their lease until it expires.
	start, cancelStart := context.WithTimeout(ctx, r.passTimeout-r.pub.RequestWait())
	defer cancelStart()

	// Loop while a pass makes progress. A pass claims at most ONE row per resource (that is
	// what keeps a resource's messages in order), so a brief with a queued create+update+delete
	// needs three passes. Waiting a full relayInterval between them would take 45s to drain a
	// backlog that is ready NOW — the recovery this table exists for should not be that slow.
	// A stored-only acknowledgement is spaced in the claim instead (see drainOnce). Bounded by the pass budget on the context and by a pass that neither publishes nor
	// rejects anything.
	// maxPasses bounds the loop. A pass is only supposed to repeat while it drains a backlog,
	// but progress is what the outbox REPORTS — a bug that published without
	// retiring would otherwise spin here forever, burning the broker on the same rows. The cap
	// turns that into a bounded pass and a resumed drain on the next tick.
	const maxPasses = 20
	total := 0
	for pass := 0; pass < maxPasses; pass++ {
		published, rejected, err := r.drainOnce(ctx, start)
		if err != nil {
			// Do not log a cancellation during shutdown, or the start budget running out
			// mid-claim, as a failure.
			if parent.Err() == nil && start.Err() == nil {
				slog.ErrorContext(ctx, "index relay could not drain the outbox", "error", err)
			}
			break
		}
		total += published
		// Nothing published or rejected means either an empty outbox or every remaining resource
		// is blocked behind a failed delivery. Either way another immediate pass would not help.
		// A rejected row no longer blocks its resource, so its successor is claimable now.
		if published == 0 && rejected == 0 {
			break
		}
		// Re-check the budget: the pass budget bounds the whole drain, not one pass.
		if start.Err() != nil {
			break
		}
	}
	if total > 0 {
		slog.InfoContext(ctx, "index relay published pending messages", "count", total)
	}
	r.prune(ctx, parent)
}

// maybeScanStale runs scanStaleIndexMessages when staleScanInterval has passed since the last run.
func (r *Relay) maybeScanStale(ctx context.Context, now time.Time) {
	if !r.lastStaleScan.IsZero() && now.Sub(r.lastStaleScan) < staleScanInterval {
		return
	}
	r.lastStaleScan = now
	scanner, ok := r.outbox.(StaleIndexScanner)
	if !ok {
		return
	}
	scanStaleIndexMessages(ctx, scanner, now)
}

// scanStaleIndexMessages reports outbox rows pending longer than staleIndexAge (#776). Before it,
// a row the relay could not deliver (retried hourly for days, holding its resource's later rows
// behind it) left no trace in this service's logs.
//
// REPORT-ONLY: the outbox's supersession and the relay repair what can be repaired. The SUMMARY
// line is the one to alert on: a stable message, low cardinality, identical across replicas
// (every replica scans), like the stuck dispatch-claim sweep. The per-row lines name the
// resources, capped so a large backlog cannot bury the log.
func scanStaleIndexMessages(parent context.Context, scanner StaleIndexScanner, now time.Time) {
	ctx, cancel := context.WithTimeout(parent, staleScanTimeout)
	defer cancel()
	stale, err := scanner.StalePendingIndexMessages(ctx, staleIndexAge, staleScanLimit)
	if err != nil {
		if parent.Err() == nil {
			slog.WarnContext(ctx, "could not scan the index outbox for stale rows", "error", err)
		}
		return
	}
	if len(stale) == 0 {
		return
	}
	truncated := len(stale) > staleScanLimit
	if truncated {
		stale = stale[:staleScanLimit]
	}
	slog.WarnContext(ctx, "index outbox rows pending past the stale threshold",
		"count", len(stale), "truncated", truncated, "threshold", staleIndexAge,
		"oldest_age", now.Sub(stale[0].CreatedAt).Round(time.Second),
		"reported", min(len(stale), maxStaleDetailLogs))
	for i, m := range stale {
		if i >= maxStaleDetailLogs {
			break
		}
		slog.WarnContext(ctx, "index outbox row pending past the stale threshold",
			"message_id", m.ID, "object_type", m.ObjectType, "object_id", m.ObjectID,
			"attempts", m.Attempts, "age", now.Sub(m.CreatedAt).Round(time.Second),
			"last_attempt_at", m.LastAttemptAt, "last_error", m.LastError)
	}
}

// prune trims published history so the outbox cannot grow without bound: every brief and
// campaign mutation writes a full JSONB payload, and nothing else ever deletes one.
//
// Runs after the drain, never before — delivery is the relay's job and must not queue behind
// housekeeping. A prune failure is logged and dropped: it costs disk, never correctness.
func (r *Relay) prune(ctx context.Context, parent context.Context) {
	if ctx.Err() != nil {
		return
	}
	deleted, err := r.outbox.PrunePublishedIndexMessages(ctx, 0, 0)
	if err != nil {
		if parent.Err() == nil {
			slog.ErrorContext(ctx, "index relay could not prune published outbox rows", "error", err)
		}
		return
	}
	if deleted > 0 {
		slog.InfoContext(ctx, "index relay pruned published outbox rows", "count", deleted)
	}
}

// drainOnce runs a single claim-and-publish pass. The outbox claims and starts each delivery
// under start; the delivery itself runs under pass, so a request started in time is waited out.
func (r *Relay) drainOnce(pass, start context.Context) (published, rejected int, err error) {
	deliver := func(_ context.Context, m *model.OutboxMessage) error {
		payload, aerr := r.stamp(pass, m.Payload)
		if aerr != nil {
			// A row we cannot parse can never be published, and one whose project could not be
			// resolved must not be published slug-keyed. Returning the error records it on the
			// row and leaves it pending rather than retiring it.
			return aerr
		}
		if rq := r.requester(); rq != nil && m.SyncRequested {
			return rq.SendIndexRequestWithin(pass, m.ObjectType, m.ObjectID, payload, r.pub.RequestWait(), true)
		}
		return r.pub.PublishRaw(pass, m.ObjectType, m.ObjectID, payload)
	}
	// A publisher whose acknowledgement means only "stored" (the legacy subject, retired on
	// JetStream's PubAck before the indexer applies it) has its rows spaced in the claim: a row
	// is claimed only when nothing for its resource was published within storedOnlySpacing, by
	// any pod (#776). Request/reply rows are retired only once applied and need no spacing.
	if sp, ok := r.pub.(StoredOnlyAcker); ok && sp.AckMeansStoredOnly() {
		if spaced, ok := r.outbox.(SpacedOutbox); ok {
			return spaced.DrainPendingIndexMessagesSpaced(start, 0, r.lease, storedOnlySpacing, deliver)
		}
	}
	return r.outbox.DrainPendingIndexMessages(start, 0, r.lease, deliver)
}

// requester returns the publisher as an IndexRequester when it delivers over request/reply,
// and nil otherwise: the legacy subject has no sync and no completion signal.
func (r *Relay) requester() IndexRequester {
	rq, ok := r.pub.(IndexRequester)
	if !ok || !rq.RequestReplyEnabled() {
		return nil
	}
	return rq
}
