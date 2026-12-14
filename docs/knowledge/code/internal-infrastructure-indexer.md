---
type: "Code Concept"
title: "internal/infrastructure/indexer"
description: "Publishes brief and campaign snapshots to NATS for the platform Query Service, which indexes them into OpenSearch."
resource: "internal/infrastructure/indexer"
---

# internal/infrastructure/indexer

Publishes resource snapshots so the Query Service can serve the lists and revision history this
service deliberately does not implement (architecture **D5**).

## The contract comes from the INDEXER, not the query service

The message is `lfx-v2-indexer-service`'s `LFXTransaction`
(`internal/domain/contracts/transaction.go`, `pkg/types`):

| Field | Notes |
|---|---|
| `action` | **Past tense only**: `created` / `updated` / `deleted`. The V2 validator REJECTS the imperative forms, so `create` would discard every message. |
| `headers` | Must carry a NON-EMPTY lower-case `authorization`. `validateV2Headers` drops any V2 message without it, so the caller's bearer token is threaded from the request — including through async dispatch, where it is captured at `Orchestrator.Start`. |
| `data` | The resource snapshot for created/updated. For **deleted** it must be the bare object-id STRING — the indexer type-asserts it and rejects an object with "expected string", so a document there means the resource is never removed from search. |
| `indexing_config` | `object_id` plus the FGA fields. Without it the resource cannot be authorized or found. Also carries the SEARCH metadata: the Query Service applies `name=` against top-level `name_and_aliases` and `parent=` against `parent_refs` — a value nested in `data` is NEVER consulted, so a resource with empty name metadata indexes cleanly and is then unfindable by name. Briefs publish their event slug; campaigns their campaign name. |

**`object_type` is NOT in the payload.** The indexer derives it from the SUBJECT — the legacy
`lfx.index.<object_type>`, or `lfx.indexer.index.<object_type>` with `INDEXER_REQUEST_REPLY` on
(see "Request/reply delivery" below) — and a service can only publish to subjects for its own
resource types, which is how that boundary is enforced.

FGA values come from architecture **D2** (no new object types; only relations on `project`), so
both the access and history checks are `campaign_manager` on `project:<projectId>` — this
service has no read-only audience that would justify separate relations. `public` is always
false: every resource is project-scoped.

**The project is keyed by UID at publish time (#590), behind `INDEXER_RESOLVE_PROJECT_UID`.**
Briefs and campaigns store the project SLUG, and `NewTransaction` writes `project:<slug>`.
OpenFGA keys projects by UID, so the Query Service's per-row `campaign_manager` check on
`project:<slug>` matches no tuple and filters every row out for every reader. The gateway avoids
this by resolving the slug before its own check (`ruleset.yaml`,
`project_slug_resolver_contextualizer`). With the flag exactly `"true"`, the container gives the
relay an `accesscheck.Checker` as its `ProjectUIDResolver` (`Relay.WithProjectUIDResolver`).
When the relay stamps a row, `keyOnProjectUID` then:
- resolves the slug over `lfx.projects-api.slug_to_uid`, cached for 30 seconds (about one pass,
  because a message published from a stale entry is retired and cannot be repaired);
- sets `access_check_object` and `history_check_object` to `project:<uid>`;
- sends `parent_refs` as `project:<uid>` followed by `project:<slug>`, so a reader filtering by
  either parent finds the document.

A message already keyed on a UID is left alone, and so are the stored row and every other field.
A failed lookup, or an answer that is not a UUID, fails the delivery, so the row stays pending and
is retried; publishing it slug-keyed would index a document nobody can read. A failure is
remembered for 30 seconds, so the other rows of that project fail fast instead of each waiting
out the resolver's timeout. A slug the project service DEFINITELY does not know
(`accesscheck.ErrProjectNotFound`, a `not_found` reply) is published as written instead. It would
never resolve, and holding it would also hold that resource's later delete, so it is published
slug-keyed, which fails closed. **Rollout:** turn the flag on before `INDEXER_SERVICE_TOKEN` exists.
The relay retires the backlog as soon as it has a token, so rows drained with the flag off stay
slug-keyed. The container warns when it has a token and the flag is off. A DELETE is never held on the lookup, because the indexer removes by
object id. The newIndexRelay wiring is pinned by a source-level test, since the live boot path
needs PostgreSQL and NATS. **Accepted risk:** the slug is resolved at publish time, so a slug
reassigned between a write and its publish keys the document on the new project. That is no
wider than the REST path, and the document is corrected by its next write. Resolving at publish time rather than at
write time means rows already pending are published correctly without being rewritten. That
covers every row in an environment whose relay has idled for want of `INDEXER_SERVICE_TOKEN`.
Documents already indexed slug-keyed are corrected by their next write.

## Same-resource publishes are serialized

The indexer does NO version comparison — it overwrites the current document with whatever
arrives last. Two writers committing v2 then v3 can reach `Publish` in the reverse order, and
the index then holds v2 permanently: both writers believe they succeeded, so no later write
repairs it.

`NATSPublisher` therefore holds a per-object-id lock across marshal+publish+flush. Different
resources never contend.

This orders the PUBLISH, not the commit — two writers that commit in one order and call
`Publish` in the other are still mis-ordered. Closing that needs the outbox pattern (tracked
separately); this removes the far more common in-process reordering.

### The mistake worth remembering

An earlier version published a FLAT body copied from `lfx-v2-query-service`'s
`TransactionBodyStub`. That type is the `_source` shape the indexer **produces** after
processing a message — not what a producer sends. Publishing it meant every message was dropped
before indexing, and nothing in this service errored: it looked fully wired and indexed nothing.

When in doubt, read the CONSUMER's contract. `TransactionBodyStub` describes the output.

## Best-effort by design

`Publisher.Publish` returns no error, and the call sites do not check one. The database is the
source of truth; a publish failure costs discoverability until the resource's next write, never
correctness. Making indexing able to fail a write would turn a NATS outage into a
campaign-service outage.

The same reasoning applies at startup: an unreachable broker logs and returns a `Noop` rather
than blocking boot. `Noop` also stands in when `NATS_URL` is empty, so the five write paths
publish unconditionally instead of nil-checking at each one.

NATS **core**, not JetStream — which is **at-most-once**. A dropped message is lost.

**This does not self-heal**, and an earlier version of this document wrongly said it did. A
dropped document is repaired only by a SUBSEQUENT write, and several writes have no successor:
archiving a brief is terminal, and a created-then-never-edited campaign may never be written
again. Since the Query Service serves lists and history FROM the index, the result is
user-visible staleness, not a cache miss.

Bounding the publish flush narrows the window but cannot close it: the process can die between
the commit and the publish regardless.

## The outbox closes it

**The drain CLAIMS its batch** with `SELECT ... FOR UPDATE SKIP LOCKED`, holding the row locks
across the publish and the retire (the publish is passed down as a callback for exactly this
reason). An unclaimed read let every replica load the same batch, so a slow pod could publish an
earlier `updated` after a faster one had already published the later `deleted` — resurrecting an
archived document ACROSS replicas, which rolling deploys make routine.

**Exclusivity alone is not enough.** `SKIP LOCKED` will skip an older LOCKED row for object X and
hand a second pod the NEWER row for the same X, publishing an update before its create. So the
claim also carries a `NOT EXISTS` predecessor check: a row is claimable only when no older
pending row exists for the same `(object_type, object_id)`. That means at most ONE message per
resource per pass, and a failed delivery blocks only its OWN resource — publishing past it would
reorder that resource's history. Verified against a live PostgreSQL 16: with one pod holding
`b1`'s create, a concurrent pod claimed ZERO rows rather than `b1`'s update.

**A failed row BACKS OFF** (`last_attempt_at` + `2^attempts` seconds, capped hourly). Blocking one
resource is only acceptable while it stays confined to that resource: `attempts` was recorded but
never affected eligibility, so a poison message was re-selected on every pass, and once enough of
them sat as the oldest resource heads they consumed the whole batch — starving every newer write.
Measured on 50 poison heads plus one new write: without backoff the batch was 50 poison rows and
the new write was never indexed; with backoff it was the new write alone. The exponent is capped
separately from the seconds because `attempts` is unbounded and `POWER(2, n)` would overflow.

**Ordering is by `id`, never `created_at`.** `created_at` defaults to `now()`, which is
TRANSACTION-START time in PostgreSQL: a transaction that began earlier but wrote later gets an
EARLIER timestamp, so sorting by it can invert the committed order of two mutations. `id` is a
`BIGSERIAL` assigned at INSERT and has no such inversion. The partial index is keyed
`(object_type, object_id, id)` to serve both the predecessor check and the ordering.

Because a pass takes one row per resource, `drain` LOOPS while it makes progress (bounded by a
pass cap and the pass deadline) — otherwise a queued create+update+delete would need three ticks
and take 45s to drain a backlog that is ready immediately. Since #776 a publisher whose
acknowledgement means only "stored" (the legacy subject) has its rows spaced in the claim
instead (see below); the loop still runs and moves other resources along.

**Campaign writes co-commit too.** Campaign creation is ASYNC — the dispatch runs on the
orchestrator's root context, long after the request returned — so publishing with the JWT
captured at `Start` could fail on an EXPIRED token, and with no outbox row there was nothing to
retry: the campaign stayed permanently unsearchable.

**EVERY brief mutation goes through the outbox** — create, replace, approve AND archive — not
just the terminal archive. A direct post-commit publish cannot be ordered against an outbox
replay: a replace could commit, stall before publishing, and land its update AFTER the archive
had been replayed and its row retired, putting a deleted brief back in the index with no pending
tombstone left to repair it. The publisher's per-object lock cannot prevent this — it is
process-local and orders calls only as they arrive, which says nothing about a stalled replica.
Routing every write through the table gives each brief ONE ordered sequence, which is also what
makes the ordering correct ACROSS replicas.

**Published rows are PRUNED after a retention window** (7 days), a few thousand per relay pass.
Every brief and campaign mutation writes a full JSONB payload and nothing else ever deletes one,
so without this the table, its backups, and the vacuum workload grow until storage runs out — and
the partial pending index stays small either way, which is exactly why the growth would go
unnoticed. PENDING rows are NEVER pruned, at any age. They are undelivered work and this service has no
full-reindex path, so discarding one is UNRECOVERABLE — and the cases that matter are exactly the
ones with no later write to repair them (a terminal brief archive, a created-then-never-edited
campaign). An age-based sweep cannot tell "the indexer has been down for a month" from "this
message is obsolete", and guessing wrong loses data permanently.

Unbounded growth is therefore prevented at the SOURCE: when indexing is DELIBERATELY disabled
(`NATS_URL=""`) the payload builder is nil and no row is written at all —
the only place that distinction can safely be made, since the relay cannot tell "disabled
forever" from "broker down for an hour".

That gate keys on the CONFIG flag (`DisableIndexing`), never on "is the publisher a Noop":
`NewNATSPublisher` also returns a Noop when the broker is merely UNREACHABLE at boot, and the
publisher is never re-dialled. Gating on the type would make a pod that started during a broker
restart skip the outbox for its ENTIRE life, losing those writes permanently — strictly worse
than the growth the gate prevents. A missing CREDENTIAL is likewise not covered: both are
transient states whose rows are real work, and the relay drains them on recovery. Pruning runs
AFTER the drain (delivery must not queue behind housekeeping) and a prune failure is logged and
dropped: it costs disk, never correctness.

`index_outbox` (migration 000010, lease columns added in 000011) holds a fully-marshalled message
written in the SAME transaction as its resource, so it commits if and only if the resource does.
`indexer.Relay` drains it every 15s and at startup — the likeliest reason rows are pending is that
this pod's predecessor died mid-publish.

- **A drain is THREE short transactions, not one long one — and the publish is in none of them.**
  Claim (stamp a lease, commit), publish outside any transaction, then settle each outcome in its
  own transaction. An earlier revision held ONE transaction across the whole pass, which meant a
  pool connection stayed checked out for up to the whole pass budget while the relay waited on NATS.
  With a small pool that blocks every brief/campaign write and the readiness query — turning the
  broker degradation this table exists to ISOLATE into a service outage — and the `pgxpool.Close`
  at shutdown waits on that connection, defeating the bounded `Relay.Stop`.
- **`leased_until` carries exclusivity across the publish, because row locks no longer can.**
  `FOR UPDATE SKIP LOCKED` still makes the CLAIM atomic between replicas, but its locks end when
  the claim commits. The lease is stamped in the SAME statement that selects the rows (a split
  select-then-update would let two pods read one unleased row), and a row is claimable only when
  its lease is absent or EXPIRED. An expiry rather than a permanent flag is what makes a crashed
  pod recoverable: its rows return to the pool instead of wedging their resource forever.
  The lease must exceed the pass budget PLUS the settle budget (5s), or a lease dies mid-publish
  and a peer republishes behind the pod still working. The relay sizes both from the publisher's
  request wait (`relaySizes`). A publisher that waits for nothing (a Noop) keeps a 30s pass and
  a 60s lease, as before request/reply (`relayPassTimeout`, `relayLease`; `leaseDuration` is the
  same 60s as the floor `claimLease` applies, and `relayPassBudget` mirrors the 30s pass in the
  postgres package). A NATS publisher, on either subject since #776, gets the wait plus 70s and
  the lease the pass plus 60s: 120s and 180s at the default wait. The relay passes its lease to
  `DrainPendingIndexMessages`. The cost is recovery latency: a crashed pod's rows, rows a pass
  claimed but had no budget left to start, and rows whose request a shutdown abandoned, wait for
  the lease to expire (180s at the default wait).
- **Both settle paths are guarded on still HOLDING the lease.** Retiring or stamping a failure on
  a row whose lease expired would race the peer that now legitimately owns it, or corrupt that
  peer's backoff accounting. The guard makes the write a no-op instead. Delivering twice is safe
  (the indexer overwrites by object id); writing a row you no longer own is not.
- **Settle runs on a context DETACHED from the pass.** At shutdown the publish above may have
  already succeeded; settling under a cancelled context would leave a delivered message pending,
  and for a failure would lose the attempt stamp that drives the backoff.
- **The predecessor check deliberately ignores the lease.** An older row LEASED by another pod is
  in-flight, not absent, so it must still block its successor — otherwise this pod publishes an
  update while a peer is still publishing the create, the exact reordering the predicate prevents.

- **No credential is ever stored.** The row carries an EMPTY authorization header and the relay
  stamps a service credential (`INDEXER_SERVICE_TOKEN`, wired in the chart as an `optional`
  `secretKeyRef` on `lfx-v2-campaign-service-secrets`; optional so a cluster missing the key
  still starts, with the relay idling rather than draining) at publish time. The table is JSONB
  retained for audit with no pruning, so writing the caller's JWT would persist a live
  credential indefinitely.
- **A publisher that did not send must not retire rows.** `Noop.PublishRaw` therefore reports
  FAILURE — otherwise a pod started with indexing disabled would silently drain every pending
  message as delivered, permanently defeating recovery for messages that never left the process.
- **The ACK request is CONTEXT-AWARE** (`RequestWithContext`, not `Request`; the indexer's
  `types.SendIndexRequest` uses the same call). The duration-only form cannot be interrupted: at
  shutdown `Relay.Stop` returns after `relayStopTimeout` (250ms) while an in-flight request would
  run its full wait (`INDEXER_REQUEST_TIMEOUT`, 50s by default, on either subject since #776),
  overrunning the composed shutdown bound. (The publish no longer holds a claim transaction — see the three-transaction
  drain above — so it can no longer block `pgxpool.Close` as well.) The deadline is a CHILD of the
  pass context, so whichever ends first wins. Verified live: cancellation ends the request in
  ~200ms.
- **`deleted` writes a TOMBSTONE, not a physical delete — and the platform does not yet filter
  it.** Verified across both repos: `lfx-v2-indexer-service` sets `deleted_at` and retains
  `object_ref`/`latest` (`indexer_service.go`, `ActionDeleted` branch; its `StorageRepository.Delete`
  performs a real OpenSearch delete but nothing calls it), while `lfx-v2-query-service`'s search
  template filters `must: [{"term": {"latest": true}}]` with NO `deleted_at` exclusion
  (`opensearch/template.go`). So an archived brief remains discoverable as a tombstone.
  `ActionDeleted` is still the correct action to send — it is the only one that records the
  archive at all, and it carries `deleted_at` for a consumer that filters on it. Closing the gap
  needs a query-service filter (or physical delete in the indexer); it CANNOT be fixed from this
  service, and it affects every platform resource type, not just briefs.
- **A FLUSH IS NOT AN ACK.** `PublishRaw` uses NATS request/reply, not publish-and-flush: a flush
  only confirms the bytes reached the BROKER. On the legacy subject the indexer subscribes to
  `lfx.index.*` with reply support and answers `"OK"` on success or `"ERROR: ..."` on any
  envelope/config/data rejection (`IndexingMessageHandler.HandleWithReply`). Only a literal `OK`
  retires the row; a rejection or a missing responder leaves it PENDING with the reason recorded
  on it, because the legacy `ERROR:` carries no class. Treating a flush as delivery silently
  retired rows for messages the indexer had REFUSED — the same drop the outbox exists to prevent,
  but harder to see, because every row looked delivered. The request/reply subject's classified
  replies are below.
- **On the legacy subject the reply is JetStream's PubAck, not the indexer's `OK` (#776).** The
  deployed indexer reads `lfx.index.>` only through its `index-events` JetStream stream (durable
  consumer, MaxDeliver 5); the core queue subscription that answered `OK` is a compatibility
  helper it no longer starts. So a request on `lfx.index.<type>` is answered by the JetStream
  server with `{"stream":"index-events","seq":N}`, and the literal-`OK` check read that as a
  rejection: every legacy row stayed pending, was stored (and applied) again on every retry, at
  most hourly, and held back every later row for its resource, deletes included. That is how
  abandoned campaigns stayed listed in prod. `isIndexStreamPubAck` now counts a PubAck from the
  `index-events` stream (`indexerconstants.StreamNameIndexEvents`) as delivered, which is what the
  cutover note below already assumed. A PubAck from another stream, or one carrying an error (the
  stream refused the message), is not. `TestPublishRaw_LegacySubjectAcceptsTheIndexStreamsPubAck`
  runs it against an embedded JetStream server.
- **A PubAck means stored, not applied, so legacy rows are spaced in the claim.** The indexer's
  stream consumer applies messages on a worker pool with no per-object order, and NAKs and
  redelivers a failed one with delays of 1, 2, 4 and 8s (MaxDeliver 5). A resource's next row
  sent right behind the last could be applied first (a late `created` after its `deleted`
  re-lists the resource). `NATSPublisher.AckMeansStoredOnly` is true on the legacy subject, and
  `Relay.drainOnce` then claims through `OutboxRepo.DrainPendingIndexMessagesSpaced` with
  `storedOnlySpacing` (30s): `drainClaimQuery` ($5) claims a row only when no row for its
  resource was published within the spacing. The check is on the shared table (partial index
  `idx_index_outbox_recent_published`), so it holds across replicas and after a pass that ran
  long, not only within one pod's loop; `TestLivePublishSpacingHoldsAcrossReplicas` pins it with
  two repos. That narrows the window; it does not close it. Two limits remain on the legacy
  subject: a message the indexer fails five times is dropped there after its row was retired, and
  a redelivery whose processing runs past 30s can still land after the next row. Request/reply
  (`INDEXER_REQUEST_REPLY=true`) retires a row only once applied, is not spaced, and has neither
  limit; it is the real fix.
- **The legacy ACK wait is `INDEXER_REQUEST_TIMEOUT`, not 3s (#776).** An indexer answering
  `lfx.index.*` on its core subscription replies only after indexing with `refresh=wait_for`,
  under its `OPENSEARCH_TIMEOUT` (30s by default), so the old 3s wait could fail a slow success.
  `WithAckTimeout` (wired in `newIndexPublisher` when the switch is off) applies
  `INDEXER_REQUEST_TIMEOUT`, default 50s, with the same ceiling and warning as request/reply.
  `RequestWait` reports it on both subjects, so the relay's pass and lease are sized from it
  (`relaySizes`: 120s pass, 180s lease at the default). `publishTimeout` (3s) now bounds only the
  direct `Publish` flush. A PubAck arrives in milliseconds, so the longer wait costs nothing when
  JetStream answers.
- **A wait that runs out is named: `model.ErrIndexAckTimeout`.** On either subject, a request
  whose own wait ended with no reply wraps it (with the `context.DeadlineExceeded` cause), so the
  row's `last_error` and the outbox's WARN say the indexer may have applied it. It is still a
  plain retry with backoff, never a rejection. A context that ended first is not a timeout
  (`ackTimedOut`), and on request/reply an X-Sync wait cut short stays
  `ErrIndexDeliveryAbandoned`.
- **An interrupted legacy request is abandoned, not failed.** A legacy request cut short by the
  caller (the relay's shutdown) or by its connection closing may already be stored for the
  indexer, so `PublishRaw` reports `model.ErrIndexDeliveryAbandoned`, as `sendIndexRequest` does.
  The outbox keeps the row's lease (`recordAbandonedSQL`), so until it expires the row still
  blocks its resource and supersession skips it: the resource's next row, a delete say, is not
  sent ahead of a create that may still be applied. `TestPublishRaw_LegacyInterruptedRequestIsAbandoned`
  pins it.
- **Nor may a publisher that never FLUSHED.** `conn.Publish` only buffers, so `PublishRaw`
  returns the context error when the context has already ended rather than reporting a delivery
  it never confirmed. Checked FIRST — before the connection guard and the per-object lock —
  because `flushBudget` consults only the DEADLINE, so a context cancelled without one would
  otherwise report a full budget and flush anyway.
- **Nor may a publisher whose message will be REJECTED.** With no `INDEXER_SERVICE_TOKEN` the
  stamp would write an empty authorization header: NATS accepts the publish, so the row is
  retired, while `validateV2Headers` drops the message at the far end. `Relay.drain` therefore
  skips the whole pass (warning once) rather than draining the outbox into a black hole. Rows
  stay pending and publish once the token is configured.
- The payload is FROZEN at write time. The relay never re-derives it, so a later contract
  change cannot alter the meaning of a message enqueued under the old one.
- A publish that succeeds but fails to retire its row REPUBLISHES next pass. Safe: the indexer
  overwrites by object id, so a duplicate is a no-op — the right trade against dropping it.
- The stamp decodes into a MAP, not a `Transaction`: `objectType` is unexported and never
  serialized (the indexer derives it from the subject), so a struct round-trip would silently
  lose it. The relay routes from the outbox ROW instead.
- `PublishRaw` takes the same per-object lock as `Publish`, so a replayed message cannot
  interleave with a live one for the same resource.
- Wired for **archiving a brief** — the terminal write with no "next write" to repair it, which
  is the case that motivated this. Every index write now goes through the outbox (brief and
  campaign writes and `cmd/reindex`); nothing in production calls `Publisher.Publish`. Outbox
  rows are sent only by the relay and, for its own rows, an `X-Sync` request, which uses the
  relay's claim and settle (see below); with request/reply off only the relay sends.

Publishes are also correct when they succeed, bounded so they cannot overrun shutdown, and
serialized per resource so a late message cannot overwrite a newer one.

## A stuck head no longer holds its resource (#776)

The claim sends one row per resource per pass, oldest first, so a head row that keeps failing
used to hold every later row for its resource forever. `OutboxRepo.supersedeStuck`
(`supersedeQuery`, migration 000065) runs in its own short transaction just before each claim:

- **When.** Only for a resource whose OLDEST pending row (not published, failed or superseded)
  has failed delivery at least once (`attempts > 0`) and which has a newer pending row. A head
  never tried is not stuck, so the normal path still delivers every action in order.
- **What.** Every pending row older than the newest one, middle rows included, gets
  `superseded_at` and `superseded_by` (the newest row's id) and loses its lease. The newest row
  is then claimable in the same pass. `published_at` stays NULL (nothing was delivered) and
  `failed_at` is never touched. Only the relay's claim runs it: an X-Sync wait claims once per
  row on every 200ms poll, so a row it waits on behind a stuck head is unblocked by the relay's
  next pass instead.
- **Why it is safe.** Every payload is a full snapshot (`created`/`updated` carry the whole
  document; `deleted` is terminal), and the indexer writes the document with a bulk `index`
  (full overwrite by `object_ref`) and accepts an `updated` or `deleted` for an object whose
  `created` it never saw (`GenerateTransactionBody` builds each action independently). Sending
  only the newest row reaches the state the whole sequence would. The one difference is the
  indexer's per-action event (`lfx.campaign.created`): a superseded `created` never emits one.
  No consumer of those events exists in this service.
- **Bounded.** It starts from pending rows that have been tried (partial index
  `idx_index_outbox_attempted_pending`, normally a handful), keeps those that head their resource
  and have a newer pending row, and takes at most `supersedeBatch` (100) resources per pass. An
  untried backlog costs nothing; a larger stuck set is worked through over later passes.
- **Leases and concurrency.** A row under a live lease is in flight, or abandoned with a lease
  that outlasts the indexer's timeout; it is never superseded and keeps blocking its successor.
  The REPLACEMENT row is locked together with the rows it replaces, all with `SKIP LOCKED`, and
  must still be pending when locked. So while one pod moves rows onto a replacement, no other
  pod can supersede that replacement onto a newer row until the first commits. Nothing waits, so
  two pods never deadlock. `TestLiveConcurrentSupersessionKeepsTheSyncFlagOnARowThatIsSent`
  holds one pod's transaction open while a second pod runs.
- **X-Sync.** `IndexMessageStates` follows the actual `superseded_by` links (a recursive CTE, at
  most 32 hops) to the row at the end of the chain and reports its state; a link to a pruned row
  reads as published. A row of the same resource that is not on the chain never answers for it.
  A superseded row's `sync_requested` moves to its replacement in the same statement as the
  supersession (the `inherited` CTE), and never onto a row that is already superseded.
- **Prune.** Superseded rows are delivered history: `pruneQuery` removes them after the
  retention window, through their own partial index.
- **Signal.** Each superseded row logs one WARN, `index message superseded by a newer message for
  the same resource`, with `message_id`, `superseded_by`, `object_type`, `object_id`, `attempts`
  and `last_error`.
- **Rollback.** A binary that predates 000065 would resend a superseded row's stale document. The
  chart's `Recreate` strategy keeps one from running beside this release on deploy, and the down
  migration stamps `published_at = superseded_at` before dropping the columns. An image-only
  rollback that keeps the schema needs that UPDATE run by hand, as for failed rows.

On deploy, prod's stuck rows clear without a manual step: a stuck `created` with a `deleted`
behind it is superseded on the first relay pass and the delete is sent, and a lone stuck row is
acknowledged by its next retry now that the PubAck counts.

## Failures and stuck rows are logged (#776)

- **Every retried failure.** `settle`'s default branch (a failure with no verdict: no reply, no
  responder, transient) logs `index message delivery failed; it stays pending and retries after a
  backoff` with `message_id`, `object_type`, `object_id`, `attempts` (after this failure),
  `ack_timeout` and `error`, once per settle that this pod's write applied. It logged nothing
  before, so a row retried hourly for days left no trace.
- **Stale rows.** Every `staleScanInterval` (5 min, the stuck-claim sweep's cadence) the relay
  runs `OutboxRepo.StalePendingIndexMessages` for rows pending longer than `staleIndexAge` (10
  min), before its token check, so an idle relay's backlog shows too. It logs one summary,
  `index outbox rows pending past the stale threshold` (`count`, `truncated`, `threshold`,
  `oldest_age`), the line to alert on, then up to 10 `index outbox row pending past the stale
  threshold` lines naming each row. Report-only.

## Request/reply delivery (GH-2024), behind `INDEXER_REQUEST_REPLY`

With `INDEXER_REQUEST_REPLY` exactly `"true"` (`indexer.WithRequestReply`, wired in
`newIndexPublisher`), `PublishRaw` sends each stamped row through the indexer's reference helper
`types.SendIndexRequest` (`lfx-v2-indexer-service/pkg/types/delivery_client.go`) to
`lfx.indexer.index.<object_type>`, the subject in the indexer contract
(`docs/indexer-contract.md`). Nothing then reaches `lfx.index.*`. The call stays inside
`PublishRaw`, under the per-object lock, and the object type still comes from the outbox row.
Any other value keeps the legacy subject, wait and reply handling.

- **The payload is decoded, not rebuilt.** The helper marshals a typed `types.IndexRequest`, so
  `decodeIndexRequest` decodes the stamped row into one with `json.Decoder.UseNumber`: `data` is
  `any`, and a plain decode would turn its numbers into `float64` and re-encode large or precise
  values differently. `TestDecodeIndexRequest_KeepsEveryFieldOfTheStoredShapes` pins that the
  brief, campaign and delete shapes keep every field and number literal, with and without the
  project-UID rewrite.
- **Reply classes** (`types.ClassifyIndexReply`): `OK` retires the row. `ERROR: transient: ...`,
  any unexpected reply, no reply within the wait, and no responders are all `Retry`: the row stays
  pending with the existing backoff. `ERROR: rejected: ...` is `Drop`: `PublishRaw` returns
  `model.ErrIndexMessageRejected` and the outbox moves the row to FAILED.
- **Failed rows** (`index_outbox.failed_at`, migration 000061). `markFailedSQL` stamps
  `failed_at`, `last_error` and the attempt under the same lease guard as the other settle writes,
  then logs ONE ERROR line ("index message rejected by the indexer; moved to failed ...") with
  `message_id`, `object_type` and `object_id`. Alerting keys on that line; there is no metric.
  The claim and the predecessor check both skip failed rows, in both modes, so the row is never
  sent again and its resource's later rows proceed. `DrainPendingIndexMessages` reports failed
  rows as `rejected`, apart from `published`, and `drain` keeps looping while either is above
  zero, so the next row goes out in the same tick. `published_at` stays NULL, so the prune keeps
  it. **Never re-queue one by clearing `failed_at`.** The indexer contract says never to retry a
  rejected request, and a cleared row is claimable at once, even while a later row for the same
  resource is in flight (claimed and sent, `published_at` still NULL): the older message could
  then land after it. After fixing the cause, run `cmd/reindex -project <slug> -kind <kind>`
  (dry run first, then `-apply -relay-ready`). It enqueues the resource's current state as a new
  row behind any pending one, so ordering holds, and re-running it is safe.
- **Wait longer than the indexer.** The per-request wait is `INDEXER_REQUEST_TIMEOUT` (default
  `DefaultRequestTimeout`, 50s), which must exceed the `INDEXER_REQUEST_TIMEOUT` of the indexer
  in the same environment (indexer `docs/indexer-contract.md`, "Timeouts"). That is 48.2s at the
  indexer's defaults; with indexer audit enabled the indexer derives its ack wait plus 8s, far
  longer, and this service's value must be raised past it. A shorter wait retries an update
  while the first attempt may still be applying on another indexer replica, and the resource's
  next row (a delete, say) can then land before it. An unset, unparseable or non-positive value
  uses the default; a value at or below 48.2s is kept with a warning; one above 10m is capped.
- **A pass never starts a request it cannot wait out.** `Relay.drain` claims and starts
  deliveries under a context that ends one `RequestWait` before the pass deadline; the delivery
  itself runs under the pass context. `sendIndexRequest` checks again right before sending, since
  the project-UID lookup and the per-object lock run in between: with less than one wait left it
  sends nothing and returns an ordinary failure (nothing is in flight, so the row is simply
  retried). Rows claimed but not started keep their lease until it expires. Index-only requests
  normally reply in milliseconds, so this only bites when the indexer is degraded.
- **An abandoned request keeps its lease.** A request cut short by `Relay.Stop`, or by its
  connection closing (`nats.ErrConnectionClosed` while the context is still live), may still be
  applied by the indexer, so `PublishRaw` returns `model.ErrIndexDeliveryAbandoned` and
  `recordAbandonedSQL` records the attempt WITHOUT releasing the lease. The lease ends at least
  one wait plus 60s after the request started, and the wait outlasts the indexer's timeout, so
  no pod resends the row, or lets the resource's next row through, until the indexer has given
  up on the first attempt (indexer contract, "Ordering": wait for one reply before sending the
  resource's next request). `TestLiveAbandonedRequestKeepsItsLease` pins it.
- **No reconnect buffer, on either subject.** `NewNATSPublisher` dials with
  `nats.ReconnectBufSize(-1)`. nats.go otherwise buffers a request sent while the connection is
  down and flushes it on reconnect; the request's timeout removes only the reply waiter, so the
  indexer could receive it after its row was retried and the resource's next row applied.
  Unbuffered, the request fails at once with `nats.ErrReconnectBufExceeded`, which the helper
  reports as `Retry`. The access-check lookups share the connection and also fail at once while
  it reconnects. `TestPublishRaw_RequestReplyIsNeverDeliveredAfterAReconnect` pins it. Since
  #776 the legacy subject drops the buffer too: a buffered legacy request could be stored after
  its row was superseded and its successor sent, putting a deleted resource back in search.
  `TestPublishRaw_LegacyIsNeverDeliveredAfterAReconnect` pins it.
- **Rollout.** Turn the switch on in an environment only after the first indexer release that
  answers `lfx.indexer.index.*` is live there, with `INDEXER_REQUEST_TIMEOUT` set past that
  indexer's timeout, and only after this service's rollout has finished (a pod from the
  previous release does not skip failed rows). Before the indexer is there nothing answers,
  the helper reports no responders as `Retry`, and rows stay pending (nothing is lost), but the
  hourly-capped backoff can delay them up to an hour after the indexer arrives. A later change
  removes the legacy path once every environment has the switch on.
- **Cutover: legacy delivery must be drained first.** On `lfx.index.*` a row counts as published
  once JetStream stores it in the indexer's `index-events` stream, not once it is applied, and
  the indexer can still apply it, or redeliver it after a failure, after a request/reply row for
  the same resource has landed. The indexer has no stale-write guard, so an old update could
  overwrite a newer delete. The flip is a rolling restart, so old and new pods would also deliver
  both ways at once. Turn the switch on in three steps, the same rule the indexer contract sets
  for moving off `lfx.fga-sync.*` ("Moving from `lfx.fga-sync.*`"):
  1. Pause the relay: roll out an empty `INDEXER_SERVICE_TOKEN` and wait for the rollout to
     finish. Every relay is then idle and rows stay pending; nothing is lost.
  2. Wait until the indexer's `index-events` consumer has acknowledged everything stored before
     the pause: its acknowledgement floor is at or past the stream's last sequence when step 1
     finished.
  3. In one rollout, set `INDEXER_REQUEST_REPLY` to `"true"` and restore the token.
- **Turning request/reply off needs the same pause.** A rolling restart would again deliver both
  ways at once: a legacy update stored by an already-flipped pod can be applied after a newer
  request/reply delete for the same resource. Turn it off in three steps:
  1. Pause the relay: roll out an empty `INDEXER_SERVICE_TOKEN` and wait for the rollout to
     finish.
  2. Wait at least `INDEXER_REQUEST_TIMEOUT`, so that a request a stopped pod abandoned has
     finished at the indexer. No consumer drain is needed: every request/reply row was applied
     when the indexer replied `OK`, and an abandoned row stays pending.
  3. In one rollout, set `INDEXER_REQUEST_REPLY` to `"false"` and restore the token.
- **Rollback: retire failed rows first.** A binary that predates 000061 treats every row with
  `published_at` NULL as pending, so it would retry a failed row for good and hold back every
  later row for that resource, including a delete. Turning the switch off does not need this
  step, because this release skips failed rows in both modes; it needs the pause above. The
  down migration stamps `published_at` from
  `failed_at` before it drops the column. An image-only rollback leaves the column, so do it in
  three steps:
  1. Pause the relay: roll out an empty `INDEXER_SERVICE_TOKEN` and wait for the rollout to
     finish, so no new row is moved to failed.
  2. Run the down migration's `UPDATE index_outbox SET published_at = failed_at WHERE failed_at
     IS NOT NULL AND published_at IS NULL` against the service database.
  3. Roll back the image with the token restored.
- **No FGA operation is sent.** Nothing in this service publishes to `lfx.fga-sync.*`, so the
  request carries no `fga` block; access stays gated on the owning project's `campaign_manager`
  relation.

## `X-Sync: true`: answer once the write is searchable (GH-2024)

A brief or campaign write sent with `X-Sync: true` answers only after the indexer has replied
`OK`, with refresh, to every outbox row the write queued. The header is on the eleven write
methods (`design/brief.go`, `xSyncAttr` / `indexWaitErrors` / `indexWaitResponses`):
`create-brief`, `update-brief`, `approve-brief`, `delete-brief`, `adopt-campaign`,
`update-campaign`, `toggle-campaign-status`, `update-campaign-budget`, `update-campaign-bid`,
`update-campaign-targeting`, `delete-campaign`. Without it, or with `false`, nothing changes.

- **Where the ids come from.** `BriefService.withIndexSync` (`internal/service/index_sync.go`)
  puts a `domain.IndexWait` on the request context; `enqueueIndexMessage` sees it, inserts with
  `sync_requested = true` and `RETURNING id`, and records the id. Every indexed repository write
  goes through that one helper, so the repositories' signatures do not change. An id from a
  transaction that rolled back names no row and counts as done.
- **Who sends.** `Relay.WaitForIndex` (`sync_waiter.go`) claims each of the request's rows with
  the relay's own claim narrowed to the ids (`DeliverIndexMessagesByID`, `$4` in
  `drainClaimQuery`), stamps it as the relay does, and sends it with `sync: true` and what is
  left of the wait (`SendIndexRequestWithin`). It settles through the relay's settle, under the
  relay's lease. A row it cannot claim (behind an older pending row for the same resource, or
  leased by a peer) is polled every 200ms until it is claimable or someone else settles it. The
  waiter never sends a row it did not queue, so a resource's rows reach the indexer in order
  whichever pod sends them. The relay also sends a `sync_requested` row with `sync`, so a row the
  wait did not reach in time keeps the flag. `sync` is set on the request and never stored in
  the payload: the legacy `lfx.index.*` subject rejects it.
- **The wait.** `INDEXER_SYNC_WAIT`, default 10s (the indexer-service demo's `WAIT_TIMEOUT`).
  It is one total for all of the write's rows. Values above 30s, LFX One's API client timeout,
  are held to 30s. The 30s also bounds the whole write: the wait is cut so the request answers
  within 30s of the service method starting (`IndexWait.Started`), because the four campaign
  updates that call an ad platform first can spend seconds there. It is separate from
  `INDEXER_REQUEST_TIMEOUT`, the relay's per-request wait.
- **Answers.** Every row published: the normal success. Any row failed (by this request or a
  peer): `502` `IndexRejected`. The wait ended, or this request's own send got a transient or
  unexpected reply: `504` `IndexPending`, answered at once without retrying inside the wait. In
  both cases the write is committed. The body is `{code, message, id, version}` (no `version`
  for a delete), so a caller must not repeat a create, and may repeat an update with `version`
  as `If-Match`. A rejection is logged once, by the settle; a pending result is logged at warn
  with the outbox ids. The message carries only the indexer's own reply (from `ERROR: ` on); a
  send that failed without one (no responder, a failed stamp) gets a fixed sentence, and its
  error is logged instead.
- **Bounded side calls.** The stamp runs detached from the request, because its project-UID
  lookup is cached for the relay too and a cached cancellation would fail every row of the
  project for 30s; the resolver bounds each lookup (5s). Each read of the rows' states is
  detached and bounded at 1s (`syncStateReadTimeout`), so a stuck pool cannot hold the handler
  past the wait. The polling runs in its own goroutine, and `WaitForIndex` answers `504` when
  the wait ends even if a stamp, send, settle or read is still running; that step finishes in
  the background under its own bounds. Without this, the stamp (5s), settle (5s) and read (1s)
  could hold a 30s wait about 11s past LFX One's 30s client timeout.
  `TestWaitForIndex_ASlowProjectLookupDoesNotHoldTheAnswerPastTheWait` pins it.
- **A claimed row that is not sent is released.** A row is claimed only with at least 250ms
  (`syncMinSend`) left, and sent only if that much is still left after the stamp. A row given
  up in between, or still claimed when the wait ends, is settled with
  `model.ErrIndexDeliveryNotSent` (`releaseUnsentSQL`): the lease is released and no attempt
  or backoff is charged, so neither the row nor its resource's later rows wait out a lease
  for a request that never went out. `TestLiveDeliverByIDReleasesRowsItDidNotSend` pins it.
- **Rolling upgrades.** A pod on the previous release does not know `sync_requested`, so it can
  send a waiting request's row without `sync`. The indexer still replies `OK` before the row is
  marked published, so the answer still waits for the indexer, but the document may become
  searchable only after OpenSearch's next refresh rather than at once. Callers should start
  sending `X-Sync` only once every pod runs this release.
- **An inline timeout keeps the lease.** With a wait shorter than `INDEXER_REQUEST_TIMEOUT`, no
  reply within it is `ErrIndexDeliveryAbandoned`, not a retry: the indexer has not given up on
  the request, so the row keeps the relay's lease (`recordAbandonedSQL`; one request wait plus
  130s, 180s at the 50s default). The cost: after a `504` the document normally appears as
  soon as the indexer finishes, but if that attempt fails the relay resends only after the
  lease expires.
- **Not honoured.** The header is ignored, with one warn line naming the reason, when indexing is
  disabled (`NATS_URL` empty), request/reply is off or the publisher is not connected, or
  `INDEXER_SERVICE_TOKEN` is empty (the relay sends nothing then). The answer is then as without
  the header, so a caller can treat success as confirmed only where request/reply is on.
- **Shutdown.** The HTTP drain is about 2s (`HTTPShutdownTimeout` is
  `DefaultShutdownTimeout` 25s minus `ContainerCloseTimeout` 23s, and
  `HTTPShutdownTimeout - HandlerDrainTimeout` is 0, so `server.go` falls back to the full 2s),
  well inside a 10s wait. A request cut off mid-send stops its send at once: the send's context
  keeps the request's cancellation. It is settled as abandoned on the settle's detached context,
  keeping the lease, and the relay delivers the row later.
  `TestWaitForIndex_ARequestEndingMidSendIsPendingAndKeepsTheLease` pins it.
- **Other writers.** The Meta ad-set and ad toggles (`meta_ad_sets.go`) and the orchestrator's
  asynchronous dispatch also queue index rows. They do not declare the header and are not
  waited for.

What core NATS does buy is that indexing can never fail a write — the property the service
actually depends on, since the database is the source of truth.

## Wiring: one publisher, injected everywhere

`SetIndexer` is **opt-in** (so the ~40 existing test call sites default to `Noop`), which makes a
missed injection silent — the service compiles, boots, serves traffic and indexes *nothing*. That
is not hypothetical: the first cut of this feature injected only on the 503-mode path, so a
**healthy** startup published nothing at all.

Two guarantees prevent a repeat:

- The publisher is built **once** in `NewContainer`, before any wiring branch, and held on the
  `Container`. All three `BriefService` paths (no-database, live fast path, 503-mode + retry) and
  both `Orchestrator` paths go through `newBriefService` / `newOrchestrator`, which inject it.
- `BriefService.IndexerIsNoop` / `Orchestrator.IndexerIsNoop` exist **only** so the container's
  wiring tests can assert every path got a real publisher.

**Both** types need it: `BriefService` publishes brief writes and campaign *updates*, but campaign
**creates** are persisted by `Orchestrator.dispatchOne`. An orchestrator left on `Noop` leaves every
newly created campaign unsearchable until some later update happens to republish it.

Retained **partial** orphans are indexed too, not just clean successes — those are precisely the
rows an operator must be able to find in order to reconcile them. Both publish on the *detached*
`persistCtx`, so a write completing during shutdown grace still reaches the index.

`NATS_URL` set to the empty string disables publishing outright. That switch is only reachable
because config resolves it with `envOrDefaultUnlessSet` (`os.LookupEnv`): the ordinary
`envOrDefault` treats empty as absent and would substitute the in-cluster default, making the
documented switch a no-op.

See [internal/infrastructure/indexer](../../../internal/infrastructure/indexer).

`CampaignDoc` also carries the campaign resource's optional `bidding_strategy` and `max_cpc_bid`
(LFXV2-2665), both `omitempty`, so they are absent from the document exactly when the API omits them.
Likewise `budget_amount` and `budget_type` (#712), the budget the row records, both `omitempty`
and present together, so a list read from the Query Service can show what a reused campaign
spends. Existing documents gain them on each campaign's next write or on a `cmd/reindex`.

## `CampaignDoc.adopted` (lfx-self-serve #3741)

`CampaignDoc` carries `adopted` (`omitempty`): `true` for a campaign bound by adopt-campaign,
OMITTED otherwise — never `false`, because the marker it is derived from
(`model.CampaignAdopted`, the `adopted` key of the row's result blob) is only as old as its stamp,
so absence reads "not recorded as adopted". It is mapped in `campaignDoc` from the campaign
result type's optional `adopted`, so the index and the API cannot disagree. Like every additive
field here it reaches existing documents only on each campaign's next write; there is no reindex.
