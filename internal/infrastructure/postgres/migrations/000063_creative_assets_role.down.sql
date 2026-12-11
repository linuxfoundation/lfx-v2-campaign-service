-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- Dropping the column DISCARDS every recorded role. Nothing else is lost: the bytes and the
-- dimensions stay, and the plan falls back to placing every asset by shape alone, as it did
-- before 000063. A re-migration restores the column empty; a re-upload of the same bytes with a
-- role then fills it again.
--
-- The constraint is dropped first and explicitly, as 000047's down does, so a partially applied
-- up migration (column added, constraint not) still rolls back cleanly.
ALTER TABLE creative_assets
    DROP CONSTRAINT IF EXISTS creative_assets_role_check;

ALTER TABLE creative_assets
    DROP COLUMN IF EXISTS role;
