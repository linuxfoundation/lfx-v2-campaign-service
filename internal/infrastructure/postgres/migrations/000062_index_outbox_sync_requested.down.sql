-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- Nothing to retire first: a row loses only its sync: true on a later request/reply delivery,
-- and is still indexed. A binary that predates 000062 never reads the column.
ALTER TABLE index_outbox
    DROP COLUMN IF EXISTS sync_requested;
