-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- sync_requested marks a row whose write was sent with X-Sync: true. A request/reply delivery of
-- such a row asks the indexer to refresh before replying (sync: true), so the document is
-- searchable once the reply is OK. It is a column, not part of the stored payload, because the
-- legacy lfx.index.* subject rejects a sync field: a payload carrying it would be refused if the
-- switch is turned off before the row is sent.
--
-- EXPAND-ONLY, safe in one release (see this directory's README): one column with a constant
-- default, so no row is rewritten, and no index or constraint change. An N-1 binary never reads
-- it and its inserts take the default, so a release revert is safe with the column in place.
ALTER TABLE index_outbox
    ADD COLUMN IF NOT EXISTS sync_requested BOOLEAN NOT NULL DEFAULT false;
