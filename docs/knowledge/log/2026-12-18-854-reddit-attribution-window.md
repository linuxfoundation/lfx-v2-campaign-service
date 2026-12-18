# 2026-12-18 — #854 Reddit attribution window

**Update** — `redditConfig.attributionWindow` (string, optional, conversions objective only) sets a
Reddit campaign's `view_through_conversion_type`: `SEVEN_DAY_CLICKS` or
`SEVEN_DAY_CLICKS_ONE_DAY_VIEW`, case-insensitive. Omitted keeps `SEVEN_DAY_CLICKS_ONE_DAY_VIEW`,
which `redditObjectiveParams` used to fix. Sent on the campaign only: under campaign budget
optimization the ad groups inherit it. Behind `REDDIT_ATTRIBUTION_WINDOW_ENABLED` (chart default
`"false"`): set while the flag is off (either value), on another objective, or not one of the two
values, it is the synchronous 400 from `PreflightCreate`, re-checked at dispatch before any Reddit
call. Not role-gated: it names no resource of the shared ad account.
