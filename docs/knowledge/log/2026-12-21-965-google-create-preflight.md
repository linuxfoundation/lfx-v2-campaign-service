# 2026-12-21 — Google create preflight answers the G14 gate with a 400 (#965)

**Fix** — `GoogleAdsDispatcher` now implements `service.CreatePreflighter`
(`internal/dispatch/googleads_preflight.go`). While `GOOGLE_ADS_DEMAND_GEN_CHANNELS_ENABLED` is not
exactly `"true"`, any `googleAdsConfig.demandGenChannels` list is refused with
`domain.ErrCreateConfigInvalid` before the create job exists, so the caller gets the promised 400
instead of a 202 and a failed job. Every other config is `ErrPreflightNotApplicable`; the
`Dispatch` guard stays as the backstop. Pinned by `TestGoogleAds_PreflightCreate`.
