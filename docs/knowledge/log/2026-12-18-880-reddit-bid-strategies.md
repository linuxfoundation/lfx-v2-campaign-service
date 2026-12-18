# 2026-12-18 — #880 Reddit bid strategies: target cost and cost cap

**Update** — `redditConfig.bidding.strategy` takes `"targetCost"` (Reddit `TARGET_CPX`) and
`"costCap"` (`MAXIMIZE_VOLUME`), each with `bidAmount` as the target cost or cost cap in the ad
account's currency. Reddit's Ads API v3 spec puts bidding on the campaign under campaign budget
optimization, so the campaign carries `bid_strategy`, the objective's `bid_type` and `bid_value`,
and every ad group (split ones included) the same strategy and bid type without a `bid_value`.
Objectives `awareness`, `traffic` and `conversions` only. Behind `REDDIT_BID_STRATEGIES_ENABLED`
(chart default `"false"`): either strategy while off, without `bidAmount`, with `video_views` or
with an amount that is not above zero, at most 1,000,000 and whole micro-units is the synchronous
400 from `PreflightCreate`, re-checked at dispatch before any Reddit call. Recorded as `automatic`.
Manual CPM is not offered: the spec's campaign `bid_strategy` enum has no `MANUAL_BIDDING`, so it
has no documented shape under CBO. Omitted, the request is byte-for-byte as before. Not role-gated.
