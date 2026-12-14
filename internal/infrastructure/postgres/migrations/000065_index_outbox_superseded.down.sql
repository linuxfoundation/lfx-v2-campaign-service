-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- Retire superseded rows before dropping the marker, as 000061's down migration does for failed
-- rows. A binary that predates 000065 treats every row with published_at NULL as pending: it
-- would resend a superseded row's stale document and hold back the row that replaced it.
-- Stamping published_at makes them terminal for that binary; the prune removes them after the
-- retention window.
UPDATE index_outbox
SET published_at = superseded_at
WHERE superseded_at IS NOT NULL
  AND published_at IS NULL;

DROP INDEX IF EXISTS idx_index_outbox_recent_published;
DROP INDEX IF EXISTS idx_index_outbox_attempted_pending;
DROP INDEX IF EXISTS idx_index_outbox_superseded;

ALTER TABLE index_outbox
    DROP COLUMN IF EXISTS superseded_by,
    DROP COLUMN IF EXISTS superseded_at;
