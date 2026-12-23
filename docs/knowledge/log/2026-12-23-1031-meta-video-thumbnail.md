# 2026-12-23 — #1031 Meta video ads: the caller's own thumbnail

**Update** — A Meta video variant may carry an `imageAssetId`, a stored image of the same brief. It is
uploaded to `/adimages` like any ad image and sent as `video_data.image_hash`, in place of the
thumbnail Meta generates. Behind `META_VIDEO_THUMBNAIL_ENABLED` (default off); while it is off such a
variant is refused, as before. An `imageUrl` on a video variant stays refused.

A video whose variants all have their own image skips the thumbnail read, and a failed read no longer
affects a variant that has one. The upload ends in time for the creatives and ads, so a slow one fails
only its own variant. Details: `architecture/meta-video-ads.md`. Source: Meta's Ad Creative
Video Data reference. Not verified against a live ad account.
