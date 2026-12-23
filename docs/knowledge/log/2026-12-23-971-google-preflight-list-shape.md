# 2026-12-23 — Google create preflight refuses a non-list gated field by its shape (#971)

**Update** — `GoogleAdsDispatcher.PreflightCreate` used to answer any non-null
`demandGenChannels` (a string, an object) with the "disabled" message while
`GOOGLE_ADS_DEMAND_GEN_CHANNELS_ENABLED` was off, and to let a non-list
`excludedContentLabels` through to a 202 whose decode then failed into the generic job error.
Both fields are now refused with a 400 saying they must be a list of strings, gate on or off
(`googleAdsPreflightListShape`). Arrays, `[]`, `null` and an absent key are read as before.
