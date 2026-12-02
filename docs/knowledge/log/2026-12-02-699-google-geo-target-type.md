# 2026-12-02 — #699 Google Ads: presence or presence-or-interest location targeting

**Update** — A Google Ads create can carry `googleAdsConfig.geoTargetType`: `presence` (or nothing,
the default) or `presence-or-interest`. It was raised in the Google Ads reviewer walkthrough on 24
Nov (finding I8), which asked for Google's location option: people in the targeted locations versus
people interested in them. Since LFXV2-3283
([2026-08-18 log](2026-08-18-LFXV2-3283-presence-geo-targeting.md)) every create pinned
`PRESENCE`, which stays the default.

- `googleads.CampaignInput.GeoTargetType` takes it. `positiveGeoTargetType()` answers
  `PRESENCE_OR_INTEREST` only for `presence-or-interest`, and all five channel creates (Search,
  Demand Gen, Display, Performance Max, Video) read it, so the restrictive reading stays the fallback.
- `validateGeoTargetType` refuses any other value in `preflightCampaignInput`, before the budget
  mutate, so a misspelling never falls back to `PRESENCE` while the caller believes the campaign was
  widened.
- `geoTargetType` is an ungated shared-account field: it names no account resource.
- Tests drive every channel's create payload and the dispatcher mapping.
- Docs: the GoogleAdsConfig field in the API catalog; the geo targeting section in the googleads
  code page.
