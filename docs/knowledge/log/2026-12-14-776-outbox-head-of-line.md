# 2026-12-14 — An index delete no longer waits behind a stuck row (#776)

**Fix** — Abandoned and deleted campaigns stayed listed by the Query Service in prod because their
index `deleted` was never sent. Two faults combined.

On the legacy subject (`INDEXER_REQUEST_REPLY` off, as in prod) `PublishRaw` retired a row only on
a literal `OK`. The deployed indexer reads `lfx.index.>` through its `index-events` JetStream
stream, so the reply is a JetStream PubAck (`{"stream":"index-events","seq":N}`), which was read
as a rejection. Every row stayed pending and was re-stored, and re-applied, on every retry, at
most hourly: the repeated `created` messages the indexer logged for the three campaigns in the
issue. `isIndexStreamPubAck` now counts a PubAck from that stream as delivered. The legacy ACK
wait is also `INDEXER_REQUEST_TIMEOUT` (default 50s) instead of 3s, because an indexer answering
on its core subscription replies only after a `refresh=wait_for`. A wait that runs out is named
`model.ErrIndexAckTimeout`. A PubAck means stored, not applied, and the indexer's stream consumer
does not keep a resource's order, so on the legacy subject the claim now takes a row only when
nothing for its resource was published in the last 30s, checked on the shared table so it holds
across replicas. That narrows the reorder window without closing it;
`INDEXER_REQUEST_REPLY=true` closes it. The legacy connection also drops nats.go's reconnect
buffer, so a request made while disconnected fails instead of landing late.

The claim sends one row per resource, oldest first, so the stuck `created` held the `deleted`
behind it for good. Migration 000065 adds `index_outbox.superseded_at`/`superseded_by`;
`supersedeQuery` runs before each relay claim and, for at most 100 resources whose oldest pending
row has failed at least once, supersedes every pending row but the newest. The replacement is
locked with the rows it replaces and `sync_requested` moves in the same statement, so two pods
cannot strand the flag. Leased and failed rows are never touched, `published_at` is never
faked, and an X-Sync claim never supersedes. X-Sync follows the `superseded_by` chain to the
replacement's state.

`settle` now logs every retried failure, and the relay logs rows pending longer than 10 minutes
every 5 minutes (`index outbox rows pending past the stale threshold`). Deploying clears prod's
stuck rows on the first relay pass without a manual step.
`dbtest.TestLiveAStuckHeadDoesNotHoldBackTheResourcesDelete` fails on the tree before the fix.
