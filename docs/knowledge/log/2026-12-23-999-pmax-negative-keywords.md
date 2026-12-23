# 2026-12-23 — Performance Max negative keywords at create (#999)

**Update** — A Performance Max create now takes `googleAdsConfig.negativeKeywords` and attaches
them as campaign-level negative keyword criteria, the request Search already sends, after the
campaign criteria and before the asset group (`pmax.go`, `targeting.go`, `campaign.go`). Behind
`GOOGLE_ADS_PMAX_NEGATIVE_KEYWORDS_ENABLED`, off by default; Search is not gated. Shared negative
keyword lists stay Search only. A test pins that the post-create add lever works on a PMax
campaign row. A `validateOnly` probe on a PMax campaign is still needed before the flag goes on.
