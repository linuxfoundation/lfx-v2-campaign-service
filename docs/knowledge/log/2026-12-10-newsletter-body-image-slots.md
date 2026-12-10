# 2026-12-10 — A newsletter issue keeps the previous issue's body images, in slots it can fill

**Update** — `ReplaceEmailBodyKeepingChrome` replaced everything between a draft's header and
footer, so the images a brand's issues carry (a meetup photo, a promo banner) were dropped with
last issue's text, and an issue had no way to carry images of its own.

- **Image slots** (`internal/platform/hubspot/content_images.go`). The content's image modules
  are slots, numbered in reading order. The staged draft keeps each module in its slot unless
  `ReplaceEmailBodyInput.BodyImages[slot-1]` supplies an image, written into that module
  (`replaceImageWidget`) or as a new `staging_image_N` module past the previous issue's images.
  A slot line in the body, `[Image N]` or `[Image N: caption]` as a top-level paragraph
  (`imageSlotMarker`), says where the slot sits; the surface writes them into the generated copy
  and the operator moves or deletes them. A body with slot lines is taken at its word (a removed
  line drops that image, `KeptChrome.BodyImagesDropped`); one with none places each image at its
  old relative position among the text blocks. `KeptChrome.BodyImages` reports each slot.
  `NewestIssueHints` now returns `NewestIssue`, with the newest issue's `BodyImages`
  (`ContentImage`: image and `Position`) beside its blocks and header.
- **The dispatch hosts this issue's own images** (`internal/dispatch/hubspot_body_images.go`).
  `hubspotConfig.bodyImages` names an image per slot, by URL or stored creative asset
  (`assetId`), with alt text and link; at most `maxBodyImages` (10). Assets are resolved
  pre-create by `resolveBodyImageAssets` through `resolveImageAsset`, the generalised
  `resolveHeroAsset`; `hostBodyImages` uploads each and `applyNewsletterContent` passes them to
  the chrome writer (the A/B variant's body B too). A failed host keeps the previous image and
  names the slot (`bodyImageFailureWarning`); slots still holding the previous issue's images
  draw `keptBodyImagesWarning`.
- **The brand row names the slots** (`design/audience_builder.go`). `body_images` on the newest
  brand-newsletters row (`audience-content-image`: `src`, `alt`, `link`, `position`) carries the
  newest issue's content images, read in the same draft read as its header
  (`readNewestIssueHints`, `audience.ContentImage`), so the surface can show the slots, draw the
  slot lines into the copy at the same places and offer an image per slot.

Tests: `content_images_test.go` (slot lines split, kept images placed by line or by position,
supplied images written in place or as new modules, a removed line drops the image, the newest
issue's slots), `hubspot_body_images_test.go` (kept image and its warning, a stored image
written into its slot, a bad slot asset and too many slots refused pre-create, an unhostable
link reported by slot), `audience_newsletters_walk_test.go` (`BodyImages` on the newest row).
The three chrome tests that pinned "last issue's image is gone" now pin it kept in its slot.
Concepts: [internal/platform/hubspot](../code/internal-platform-hubspot.md),
[internal/dispatch](../code/internal-dispatch.md).
