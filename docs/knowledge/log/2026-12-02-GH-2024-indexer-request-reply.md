# 2026-12-02 — GH-2024 Index relay: indexer request/reply, behind INDEXER_REQUEST_REPLY

**Update** — The index outbox relay can deliver to the indexer's request/reply subject
`lfx.indexer.index.<object_type>` through the indexer's reference helper `types.SendIndexRequest`
(`lfx-v2-indexer-service` `pkg/types`, pinned at a pseudo-version of `main` until the first
release containing it is tagged). Off by default; with `INDEXER_REQUEST_REPLY` unset or anything
but `"true"` the relay keeps today's subject, 3s wait and reply handling.

- `PublishRaw` now takes the object type rather than a subject, and decodes the stamped payload
  into `types.IndexRequest` with `json.Decoder.UseNumber`, so the request carries the row as
  written. A round-trip test covers the brief, campaign and delete shapes.
- Replies: `OK` retires the row; transient, unexpected and missing replies leave it pending with
  the existing backoff; `ERROR: rejected` moves it to failed.
- Failed state: migration 000061 adds a nullable `index_outbox.failed_at` (expand-only). The claim
  and the predecessor check skip failed rows in both modes, so a rejected row no longer blocks its
  resource's later rows. The drain reports failed rows as `rejected`, apart from `published`, and
  keeps looping while either is above zero, so the next row goes out in the same tick. One ERROR
  line per failed row is the alert signal; there is no metric. The down migration retires failed
  rows (`published_at = failed_at`) before dropping the column, because an older binary would
  retry them for good and block their resource; an image-only rollback runs the same `UPDATE`
  with the relay paused.
  The prune is unchanged, so failed rows are kept. Recovery is `cmd/reindex` for the resource,
  never clearing `failed_at`: a later row may be in flight, and the indexer contract says never
  to retry a rejected request.
- No reconnect buffer with the switch on (`nats.ReconnectBufSize(-1)`): a request sent while
  disconnected fails at once instead of being flushed on reconnect after its wait ran out.
- Wait: `INDEXER_REQUEST_TIMEOUT`, default 50s, which must exceed the indexer's own timeout in the
  same environment (48.2s at its defaults, far longer with indexer audit on). With the switch on
  the relay sizes its pass (wait + 70s) and lease (pass + 60s) from it: 120s and 180s at the
  default. With the switch off they stay at 30s and 60s, the sizes before this change, so the
  switch-off relay claims and leases exactly as before.
- A pass stops starting requests when less than one wait remains, and `sendIndexRequest` checks
  again right before sending. A request cut short by shutdown, or by its connection closing,
  returns `model.ErrIndexDeliveryAbandoned`; the outbox records the attempt but keeps the lease,
  so no pod resends it before the indexer has given up on it.
- `DrainPendingIndexMessages` takes the lease to claim under.
- Dependencies: adding the indexer module raises `nats.go` from v1.43.0 to v1.53.1 (and
  `slog-otel` v1.3.4 to v1.3.5, `go.yaml.in/yaml/v3` v3.0.5 to v3.0.6). `nats-server/v2` v2.14.6 is
  test-only: the indexer and live tests run against an in-process server.
- Chart: `INDEXER_REQUEST_REPLY` (`"false"`) and `INDEXER_REQUEST_TIMEOUT` (`"50s"`), with a
  rollout-order comment: switch on only after an indexer release that answers
  `lfx.indexer.index.*` is live in the environment, with the timeout set past that indexer's, and
  after this service's own rollout has finished; and a cutover that pauses the relay and waits
  for the indexer's `index-events` consumer to acknowledge everything stored before the pause.
- Docs: "Request/reply delivery" in the indexer code page, plus its subject, lease, timeout and ACK
  passages.
