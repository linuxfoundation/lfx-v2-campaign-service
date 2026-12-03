-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- Retire failed rows before dropping the marker. A binary that predates 000061 treats every row
-- with published_at NULL as pending: it would retry a failed row for good and hold back every
-- later row for that resource, including a delete. Stamping published_at makes them terminal
-- for that binary; the prune removes them after the retention window.
UPDATE index_outbox
SET published_at = failed_at
WHERE failed_at IS NOT NULL
  AND published_at IS NULL;

ALTER TABLE index_outbox
    DROP COLUMN IF EXISTS failed_at;
