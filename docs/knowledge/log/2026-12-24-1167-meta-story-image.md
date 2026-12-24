# 2026-12-24 — #1167 A separate image for Stories in a Meta ad

**Creation** — `metaConfig.variants[].storyImageAssetId` or `storyImageUrl` is a second image of a single-image
variant, shown in Stories. The variant's own image is used in its other placements. Behind
`META_STORY_IMAGE_ENABLED` (default off). Requests without it are unchanged.
Audience Network is refused beside it, because Meta's pages do not agree on that placement's positions.

Source: Meta's Placement Asset Customization and asset customization rules pages, read 2026-12-24. Not verified
against a live ad account. See [internal/platform/meta](../code/internal-platform-meta.md).
