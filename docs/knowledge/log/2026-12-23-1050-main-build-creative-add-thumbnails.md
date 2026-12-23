# 2026-12-23 — main build: creative add after the video thumbnail change

**Fix** — #1045 (add a creative on a live campaign) and #1046 (video thumbnail, #1044) merged
back to back. Each built alone, but together they did not: `resolveLinkedInImages` gained a
thumbnails result in #1046, and the new caller in `linkedin_creative_add.go` still took four values.
That caller now discards the thumbnails, which are always empty there because an added creative
names no thumbnail. No behaviour changes. See [internal/dispatch](../code/internal-dispatch.md).
