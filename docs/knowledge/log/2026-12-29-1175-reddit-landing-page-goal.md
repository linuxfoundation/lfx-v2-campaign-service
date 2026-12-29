# 2026-12-29 — #1175 Reddit's landing-page visits goal is refused before the create

**Fix** — `redditConfig.trafficGoal` `"LANDING_PAGE_VISIT"` is now the synchronous 400 `invalid campaign
config: redditConfig.trafficGoal: ...`, and is refused again at dispatch before any Reddit call. Reddit
refused it on a traffic campaign in three paused prod creates on campaign-service 1.0.79 and 1.0.80, the
last with per-ad-group budgets, and its v3 spec lists it under no objective. With per-ad-group budgets the
campaign is made before the ad group is refused, so the create left an empty paused campaign and an
unresolved record.

`CLICKS`, the default, is the only value left. The CPM bid type for this goal and the manual-bid check
against it (`CheckManualBidTrafficGoal`) are removed, because nothing can reach them.
