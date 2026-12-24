# 2026-12-24 — #1144 Meta carousel: video cards

**Update** — A carousel card may play a stored MP4 (`videoAssetId`), with its own stored thumbnail or the one
Meta generates, alone or beside image cards. Behind `META_CAROUSEL_VIDEO_ENABLED` (default off), on top of
the carousel and video flags. Card images upload first, then the videos upload and are waited for, then the
creative is sent; one unusable video stops the ad. An all-image carousel sends what it sent before.

Details: `architecture/meta-carousel-ads.md`. Sources: Meta's Video Ads guide, child attachment reference
and Advantage+ creative guide. Not verified against a live ad account; Meta's pages disagree on video
cards on Instagram.
