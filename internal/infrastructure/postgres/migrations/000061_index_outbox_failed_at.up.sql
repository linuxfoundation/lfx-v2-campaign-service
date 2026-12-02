-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- A row the indexer REJECTED (reply "ERROR: rejected: ...") fails the same way on every retry.
-- failed_at marks it: the relay's claim skips it, and so does the predecessor check, so the
-- resource's later rows proceed. published_at stays NULL and the prune ignores the row, so it is
-- kept for inspection. Never clear failed_at to retry one: a later row for the resource may be in
-- flight, and the cleared row would be claimable at once. Run cmd/reindex for the resource instead.
--
-- EXPAND-ONLY, safe in one release (see this directory's README): one nullable column, no index
-- or constraint change. An N-1 binary never reads or writes it, but it also does not skip a
-- failed row: during a rolling deploy it can claim one and hold back the resource's later rows,
-- so INDEXER_REQUEST_REPLY is turned on only after the rollout finishes. Failed rows stay in the
-- partial `published_at IS NULL` claim index; there should be few of them.
ALTER TABLE index_outbox
    ADD COLUMN IF NOT EXISTS failed_at TIMESTAMPTZ;
