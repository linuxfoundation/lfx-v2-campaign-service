# 2026-12-20 — #942 Reddit traffic goal

**Update** — `redditConfig.trafficGoal` (string, optional, traffic objective only) sets a Reddit
traffic campaign's `optimization_goal`: `CLICKS` or `LANDING_PAGE_VISIT`, case-insensitive. Omitted
keeps `CLICKS`, which `redditObjectiveParams` used to fix. Sent on the campaign and the ad group,
which campaign budget optimization requires to match. Behind `REDDIT_TRAFFIC_GOAL_ENABLED` (chart
default `"false"`): set while the flag is off (either value), on another objective, or not one of
the two values, it is the synchronous 400 from `PreflightCreate`, re-checked at dispatch before any
Reddit call. Not role-gated. Unverified live: turn the flag on after a paused create.
