# 2026-12-20 — #943 Reddit manual CPM and CPV15 bids; #882 CPV15 bid type

**Update** — With `redditConfig.adGroupBudgets` (campaign budget optimization off), a manual bid
now also works on `awareness` (CPM, 3.50 to 100) and on `video_views` with `VIDEO_VIEW_15S`
(CPV15): each ad group carries `MANUAL_BIDDING`, the bid type and `bid_value`. Behind
`REDDIT_MANUAL_CPM_CPV_ENABLED` (chart default `"false"`); recorded manual with no `max_cpc_bid`.
Behind its own `REDDIT_VIDEO_CPV15_ENABLED` (chart default `"false"`), a `VIDEO_VIEW_15S` create
sends `bid_type` `CPV15` on the campaign and ad groups (#882), as Reddit's spec requires; off it
keeps `CPM`. `VIDEO_VIEW_6S` keeps `CPM`. Source: Reddit's v3 OpenAPI document, fetched 2026-12-20. Unverified
live: probe before the flag goes on.
