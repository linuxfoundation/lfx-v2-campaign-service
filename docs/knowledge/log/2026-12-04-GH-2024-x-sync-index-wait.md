# 2026-12-04 — GH-2024 X-Sync: brief and campaign writes can wait for the search index

**Update** — The eleven brief and campaign write methods accept an `X-Sync` header (boolean,
default false). With `X-Sync: true` the write answers only after the indexer has replied `OK`,
with refresh, to every index outbox row it queued, waiting at most `INDEXER_SYNC_WAIT` (default
10s, capped at 30s). Without the header nothing changes.

- Rows: migration 000062 adds `index_outbox.sync_requested` (`NOT NULL DEFAULT false`,
  expand-only). A request's rows are inserted with it set and their ids recorded on the request
  context (`domain.IndexWait`); the relay sends such rows with `sync: true` too.
- Delivery: `Relay.WaitForIndex` claims the request's own rows with the relay's claim narrowed to
  their ids, so per-resource order and peer leases hold; a row it cannot claim is polled every
  200ms. A send with no reply inside the wait keeps the lease, as an abandoned request does.
- Answers: every row published is the normal success; a failed row is `502` `IndexRejected`; the
  wait ending, or a transient or unexpected reply, is `504` `IndexPending`. Both bodies carry the
  committed resource's id and version (no version for a delete), and only the indexer's own reply
  text.
- Not honoured, with one warn line, when indexing is disabled, request/reply is off or not
  connected, or `INDEXER_SERVICE_TOKEN` is empty.
- Chart: `INDEXER_SYNC_WAIT` (`"10s"`).
- Docs: "`X-Sync: true`: answer once the write is searchable" in the indexer code page.
