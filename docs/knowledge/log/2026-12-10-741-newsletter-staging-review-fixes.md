# 2026-12-10 — Newsletter staging: pre-PR review fixes (#741)

**Fix** — the pre-PR review of the newsletter staging enhancements found these, each now tested.

- **Two images could share one widget key.** A slot this write fills got `staging_image_<slot>`,
  and an image kept from a previous issue keeps its key. When that previous issue was itself
  staged here and had dropped or reordered slots, its kept `staging_image_N` could equal the key
  of a slot being filled, and one image silently replaced the other. `imageSlotKey` now avoids
  every kept and placed key with a letter suffix, and section ids follow the key
  (`slotSectionIDs`). UTM tagging of a newsletter now names the keys the write returned
  (`KeptChrome.ContentKeys`) instead of a `staging_` prefix, which kept images can carry too.
- **The A/B variant could lose or swap images.** It was created from the staged issue and then
  re-planned against it, so `[Image N]` resolved to the staged issue's renumbered images, even for
  a preview-text-only test. The variant is now created before the issue's content is written (a
  copy of the previous issue) and given the issue's own write with B's subject, body and preview
  text where set (`createABVariantOf`, `createNewsletterABVariant`).
- **A stale "previous issue".** The issue listing reused the brand dropdown's 15-minute walk, and
  its newest row picks the clone source. It now reuses a walk only up to `newsletterIssuesMaxAge`
  (2 minutes). A singleflight on concurrent misses was considered and not added: it would couple
  one request's cancellation to the others'.
- **`bodyImages` on other emails.** Asset ids were checked and loaded for every HubSpot dispatch
  though only a newsletter with `bodyHtml` writes slots; an event email naming a bad id was
  refused over a field it ignores. They are resolved and hosted only for that newsletter now.
- **Hero upload failure wording.** An event email was told the draft "keeps the previous issue's
  header"; it is staged without a hero, and now says so (`heroAssetNoHeroWarning`).
- **A top slot image read as the header.** `headerEndIndex` treats a `staging_image_` module as
  content (`isSlotImageKey`).
- **API catalog.** `heroAssetId`, `bodyImages` and the newsletter `abTestEnabled` behaviour are
  documented in the HubSpotConfig block, and `heroLinkUrl` / `heroImageAlt` apply to either hero
  source.

Concepts updated: `code/internal-dispatch.md`, `code/internal-platform-hubspot.md`. Tests:
`content_images_test.go`, `hubspot_body_images_test.go`, `hubspot_newsletter_test.go`,
`hubspot_hero_asset_test.go`, `audience_newsletters_walk_test.go`.
