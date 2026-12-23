# 2026-12-23 — Performance Max call, promotion, price and lead form assets (#1102)

**Update** — A Performance Max create can now carry `callExtensions`, `promotions`, `prices` and
`leadForms`, linked as campaign assets through the same Step 4b requests Search uses
(`assets.go`). Each type has its own flag, `GOOGLE_ADS_PMAX_CALL_ASSETS_ENABLED`,
`GOOGLE_ADS_PMAX_PROMOTION_ASSETS_ENABLED`, `GOOGLE_ADS_PMAX_PRICE_ASSETS_ENABLED` and
`GOOGLE_ADS_PMAX_LEAD_FORM_ASSETS_ENABLED`, all off by default. Off, PMax refuses that type before
the budget, naming its flag. The four `validateOnly` probes listed on #1102 are still needed,
one at a time; turn on only the flags whose probe passes.

**Update** — The field comments in `campaign.go`, `assets_extended.go` and the dispatch config no
longer say these four types are Search only. `TestGoogleAds_PMaxExtraAssetFlagOpensItsOwnType`
turns on each flag alone through Dispatch, so a dropped or swapped mapping line fails.
