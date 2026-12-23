# 2026-12-23 — #1014 LinkedIn bidding options

**Update** — `linkedInConfig.manualCostType` `"CPM"` (manual CPM, website visits and conversions)
and `linkedInConfig.costCapUsd` (cost cap bidding, `CAP_COST_AND_MAXIMIZE_CLICKS` /
`_IMPRESSIONS` / `_VIDEO_VIEWS`, costType `CPM`) at create, behind
`LINKEDIN_ADS_BID_OPTIONS_ENABLED` (chart `"false"`). `linkedInConfig.leadOptimization`
`"qualified_leads"` (MAX_QUALIFIED_LEAD) is always refused: li-lms-2026-11 documents no way to
confirm qualified-lead setup before the create. Every create is now checked against LinkedIn's
allowable objective × optimization-target combinations, and a manual, target cost or cost cap plan
needs a unitCost above zero, before any POST. The name-reuse lookup compares cost cap targets
exactly and a manual campaign's costType. See
[internal-platform-linkedin](../code/internal-platform-linkedin.md) and
[internal-dispatch](../code/internal-dispatch.md). Not live-probed (paused probe on #1014).
