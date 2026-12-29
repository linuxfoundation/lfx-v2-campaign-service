# 2026-12-29 — #1185 Preview a Meta ad before it is created

**Creation** — `POST /projects/{project_id}/briefs/{brief_id}/meta-ad-draft-preview`
(`preview-meta-ad-draft`) returns the address of Meta's preview of an ad that does not exist: the creative
the create would send for its first variant, in one ad format. It creates no campaign, creative or ad; a
stored image is uploaded to the ad account's image library first. Behind `META_AD_DRAFT_PREVIEW_ENABLED`,
off by default: it has not run against a live ad account. See
[Meta Ad Preview](../architecture/meta-ad-preview.md).
