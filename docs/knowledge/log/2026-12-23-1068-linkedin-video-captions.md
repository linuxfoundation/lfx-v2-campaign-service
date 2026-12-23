# 2026-12-23 — LinkedIn video captions (#1068)

**Update** — A LinkedIn video variant can carry English captions from a stored SRT file:
`linkedInConfig.variants[].captionsAssetId` at create and `captions_asset_id` on add-creative,
behind `LINKEDIN_ADS_VIDEO_CAPTIONS_ENABLED` (chart default `"false"`). The creative-asset store
admits `application/x-subrip` (migration 000067), validated structurally by
`linkedin.ValidateCaptionsSRT` on upload and again at dispatch. The Videos API upload sends
`uploadCaptions: true` and PUTs the file to the LinkedIn-hosted `captionsUploadUrl` after the parts
and thumbnail, before `finalizeUpload`. With nothing named, the request is unchanged. The live
probe on #1068 still has to confirm `captionsUploadUrl`. See
[LinkedIn Video Sponsored Content](../architecture/linkedin-video-ads.md).
