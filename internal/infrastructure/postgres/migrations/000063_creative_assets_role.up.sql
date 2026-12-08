-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- role marks what an uploaded image is FOR (#716): 'logo' or 'image'. The asset plan
-- (internal/creative) ranks by shape alone, so without it a square logo fills Google's square
-- ad-image slots and a square ad image fills the logo slots. With it, a 'logo' asset is eligible
-- only for a logo slot and an 'image' asset never fills one. NULL is "unset" and keeps the
-- shape-only behaviour every asset had before this migration.
--
-- EXPAND-ONLY, safe in one release (see this directory's README): a nullable column with no
-- default, so no row is rewritten and an N-1 binary's INSERT, which names its columns and not
-- this one, stores NULL. Its ON CONFLICT arm never touches role either, so a re-upload through an
-- N-1 pod leaves a set role alone.
--
-- The CHECK is an allow-list like creative_assets_mime_type_check. It admits NULL (NULL IN (...)
-- is unknown, and a CHECK refuses only false), and every existing row is NULL because the column
-- is added here, so the validation pass on ADD CONSTRAINT finds nothing. DROP ... IF EXISTS
-- before ADD, as 000047 does, so a re-run of a partially applied migration stays idempotent.
ALTER TABLE creative_assets
    ADD COLUMN IF NOT EXISTS role TEXT;

ALTER TABLE creative_assets
    DROP CONSTRAINT IF EXISTS creative_assets_role_check,
    ADD CONSTRAINT creative_assets_role_check
    CHECK (role IN ('logo', 'image'));
