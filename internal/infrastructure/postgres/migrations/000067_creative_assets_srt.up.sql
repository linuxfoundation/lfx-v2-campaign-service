-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- Admit application/x-subrip creative assets (#1068). A LinkedIn video variant names a stored SRT
-- caption file by linkedInConfig.variants[].captionsAssetId, and at dispatch its bytes are
-- uploaded with the video through LinkedIn's Videos API. The bytes live here (BYTEA), bounded by
-- the per-row ceiling (000029) and the per-brief quota like every other asset.
--
-- The CHECK is replaced, not widened in place, as in 000059. An SRT carries no pixel dimensions,
-- so width/height stay NULL, which 000047's pair CHECK allows. No IF EXISTS on the DROP, for
-- 000057's reason: a name mismatch must fail loudly.
ALTER TABLE creative_assets
    DROP CONSTRAINT creative_assets_mime_type_check;
ALTER TABLE creative_assets
    ADD CONSTRAINT creative_assets_mime_type_check
    CHECK (mime_type IN ('image/png','image/jpeg','video/mp4','application/pdf','application/x-subrip'));
