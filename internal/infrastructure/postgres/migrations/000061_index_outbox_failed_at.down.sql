-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- Drop the failed marker. Rows that were failed become ordinary pending rows again and are
-- retried with backoff by a binary that predates 000061.
ALTER TABLE index_outbox
    DROP COLUMN IF EXISTS failed_at;
