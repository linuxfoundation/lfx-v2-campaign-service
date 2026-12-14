-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- superseded_at / superseded_by retire a pending row that a NEWER pending row for the same
-- resource replaces (#776). Every outbox payload is a full snapshot (created/updated carry the
-- whole document, deleted is terminal) and the indexer overwrites a document by object id, so
-- once the oldest pending row of a resource has failed delivery, sending only the newest row
-- reaches the same index state the whole sequence would. Without this, a head row that keeps
-- failing holds every later row behind it forever, including the delete that removes the
-- resource from search. superseded_by is the id of the row that replaced it.
--
-- A superseded row is not published (published_at stays NULL) and not failed: the claim, the
-- predecessor check and the stale-row scan skip it, X-Sync reads its state through the row that
-- replaced it, and the prune deletes it after the retention window like a published row.
--
-- Two more partial indexes serve the relay's new predicates: idx_index_outbox_attempted_pending
-- is where supersedeQuery starts (pending rows that have been tried, normally a handful), and
-- idx_index_outbox_recent_published answers the legacy-subject publish spacing in the claim
-- (was a row for this resource published within the spacing?).
--
-- EXPAND-ONLY, safe in one release (see this directory's README): two nullable columns and
-- three partial indexes, no constraint change. A binary that predates 000065 does not skip
-- a superseded row: it would claim it as its resource's oldest pending row and resend a stale
-- document. The chart's Recreate strategy keeps such a binary from running beside this one on
-- deploy; the down migration retires superseded rows before dropping the columns.
ALTER TABLE index_outbox
    ADD COLUMN IF NOT EXISTS superseded_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS superseded_by BIGINT;

CREATE INDEX IF NOT EXISTS idx_index_outbox_superseded
    ON index_outbox (superseded_at)
    WHERE superseded_at IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_index_outbox_attempted_pending
    ON index_outbox (id)
    WHERE published_at IS NULL AND failed_at IS NULL AND superseded_at IS NULL AND attempts > 0;

CREATE INDEX IF NOT EXISTS idx_index_outbox_recent_published
    ON index_outbox (object_type, object_id, published_at)
    WHERE published_at IS NOT NULL;
