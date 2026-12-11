# 2026-12-08 — Creative asset logo/image role for the asset plan

**Update** — The asset plan (`get-asset-plan`, `internal/creative`) ranked by shape alone, so a
square logo landed in Demand Gen `squareMarketingImages`, Search `adImages` and the other square
ad-image slots (Google Ads reviewer round 2, C4). #716 records what an asset is for.

- Migration `000063`: nullable `creative_assets.role` with
  `creative_assets_role_check CHECK (role IN ('logo', 'image'))`. Expand-only; an N-1 binary
  stores NULL. The down drops the constraint and the column, discarding recorded roles.
- `upload-creative-asset` takes an optional `role` (`logo` | `image`), and `CreativeAsset`
  returns it (absent when unset). Any other value is `400` from the generated decoder, and the
  service repeats the allow-list for in-process callers.
- The checksum upsert gains its one write: `role = COALESCE(creative_assets.role, EXCLUDED.role)`.
  A re-upload of the same bytes fills an unset role and never replaces or clears a set one. Every
  other column stays as the first upload wrote it; `model.CreativeAsset` and the repository port
  now name this as the single exception to insert-only. Nothing caches asset metadata or issues
  an ETag for it.
- `creative.SlotSpec.Logo` marks a logo slot and `creative.Asset.Role` carries the role. A logo
  is eligible only for a logo slot, an image never for one, and an unset role keeps today's
  shape-only placement. `Unused` and gap semantics are unchanged.
- Google's catalog marks exactly six logo slots by a hand-set `imageSlot.logo` flag: Performance
  Max `LOGO` and `LANDSCAPE_LOGO`, Demand Gen `logoImages`, Display `logoImages` and
  `squareLogoImages`, Search `businessLogoImages` (`TestImageSlotCatalog_LogoSlotsArePinned`).
- Dispatch does not read the role.

Concepts updated: `code/internal-creative.md` (description and index bullet),
`code/internal-platform-googleads.md`, `code/internal-infrastructure-postgres.md`,
`code/internal-service.md`, `architecture/google-creative-assets.md`; `docs/api-catalog.md` gains
the role on the upload row and a row for the plan.
