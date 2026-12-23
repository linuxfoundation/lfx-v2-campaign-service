# 2026-12-23 — custom thumbnail on an added LinkedIn video creative (#1059)

**Update** — `add-linkedin-creative` gains `thumbnail_asset_id`: a stored PNG or JPEG sent as the
new video creative's thumbnail, with the create's checks and upload (#1044), behind
`LINKEDIN_ADS_VIDEO_THUMBNAIL_ENABLED`. Before this, a client that sent the field had it silently
ignored, because the contract had no such field. A named thumbnail is refused, never dropped.
Without one the request is unchanged. See
[LinkedIn video ads](../architecture/linkedin-video-ads.md) and
[internal/dispatch](../code/internal-dispatch.md).
