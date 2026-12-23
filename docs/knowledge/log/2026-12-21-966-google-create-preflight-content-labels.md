# 2026-12-21 — Google create preflight answers the G15 gate with a 400 (#966)

**Fix** — `GoogleAdsDispatcher.PreflightCreate` now also refuses any non-empty
`googleAdsConfig.excludedContentLabels` list with `domain.ErrCreateConfigInvalid` while
`GOOGLE_ADS_CONTENT_SUITABILITY_ENABLED` is not exactly `"true"`, so the caller gets the promised
400 instead of a 202 and a failed job. The preflight now decodes only the gated keys as raw JSON,
so an unrelated wrong-typed field (a `marketingImages` entry) can no longer stop the decode before
a gated list is read and let it through (#967 review). Pinned by `TestGoogleAds_PreflightCreate`.
