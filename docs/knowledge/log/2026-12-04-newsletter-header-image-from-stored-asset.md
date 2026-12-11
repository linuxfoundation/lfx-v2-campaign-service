# 2026-12-04 — A newsletter issue can carry its own header image

**Update** — `hubspotConfig.heroImageUrl` was uploaded for a newsletter and then discarded:
`applyNewsletterContent` wrote the issue with `ReplaceEmailBodyKeepingChrome`, which took no
image, so every staged issue kept the previous issue's banner with no way to change it from the
UI (the "image issue" in the 2026-12-03 feedback).

- **The chrome writer takes a header image** (`content_chrome.go`).
  `ReplaceEmailBodyInput.HeaderImage` is written INTO the module the brand's header already
  has (`replaceImageWidget`: src, alt and link; the stored width is reset to the content
  column's and the height dropped so the editor measures the new file; an empty alt keeps the
  previous one), so the header keeps its section and module settings. A draft that opens with
  text gets one image section ahead of the content (`headerImageWidget`, key
  `staging_header_image`, the hero's shape). `KeptChrome.HeaderReplaced` reports it; the
  issue-specific-header warning is skipped for a header this issue supplied.
- **An operator's own file, not a scraped URL** (`hubspot_hero_asset.go`). The optional
  `hubspotConfig.heroAssetId` names a creative asset stored for the brief
  (upload-creative-asset). `resolveHeroAsset` runs PRE-CREATE, as `resolveMicrosoftImage` does:
  scoped to the brief, priced by `GetAssetSize` against `hubspot.MaxImageUploadBytes` before
  the bytes are loaded, charged to the shared `AssetReserver`, PNG or JPEG only; every refusal
  is a `PreflightRefusal` with nothing cloned. `hostHeroImage` then uploads the bytes through
  the new `hubspot.Client.UploadImageBytes` (sniffed, hashed file name under `/email-staging`)
  or, with no asset, re-hosts `heroImageUrl` as before; a failed upload is a warning
  (`heroAssetFailureWarning`), never a failed dispatch. The same field serves an event email,
  where the hosted file becomes the hero.
- **Wiring** (`container.go`). `registerDispatchers` binds the creative-asset repo and the
  shared budget onto the HubSpot dispatcher under the same concrete-pointer guard as the
  others, and `bindCreativeAssetSharing` re-points it at the container's one reserver.

No Goa change: `hubspotConfig` is free-form JSON. Tests: `content_chrome_header_test.go`
(replace in place, insert over a text-first draft, nil keeps the draft's own),
`hubspot_hero_asset_test.go` (the stored asset written into the header with no warning, an
unknown asset refused before the clone, a refused upload reported, an event hero from an
asset), `container_test.go` / `signed_asset_wiring_test.go` (the HubSpot binds). Concepts:
[internal/dispatch](../code/internal-dispatch.md) § "A newsletter issue keeps its previous
issue's header and footer", [internal/platform/hubspot](../code/internal-platform-hubspot.md).
