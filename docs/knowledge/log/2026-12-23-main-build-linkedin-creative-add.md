# 2026-12-23 — main build: creative add against the thumbnail return

**Fix** — #1044 (#1046) added a video-thumbnail map as `resolveLinkedInImages`'s third return
value. #1045 merged just before it with a call site in `internal/dispatch/linkedin_creative_add.go`
that takes four values, so `main` at fa73e2fc8 did not compile. The add path discards the thumbnail
map: an add request carries no `thumbnailAssetId`, so the map is always nil there.
