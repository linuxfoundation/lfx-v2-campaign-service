# 2026-12-23 — LinkedIn video thumbnail (#1044)

**Update** — a LinkedIn video variant may name `thumbnailAssetId`, a stored PNG or JPEG (at most
2,000,000 bytes) uploaded as its video's thumbnail through the Videos API, behind
`LINKEDIN_ADS_VIDEO_THUMBNAIL_ENABLED` (chart default `"false"`). Off, or misused, it is refused
before anything is sent; without it a video upload is unchanged. LC8, part 1. See
[LinkedIn Video Sponsored Content](../architecture/linkedin-video-ads.md).
