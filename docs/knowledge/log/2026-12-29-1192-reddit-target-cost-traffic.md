# 2026-12-29 — #1192 Reddit target cost is refused on traffic campaigns

**Fix** — `redditConfig.bidding.strategy` `"targetCost"` with objective `traffic` is now the synchronous
400 `invalid campaign config: redditConfig.bidding: ...`, and is refused again at dispatch before any
Reddit call. A paused prod create on campaign-service 1.0.80 showed that Reddit does not support it
under campaign budget optimization, which a target cost always uses here. The ad was a carousel, whose
post is written before the campaign, so the refused create kept its claim and blocked further Reddit
creates on the brief.

`costCap` on traffic, and both strategies on awareness and conversions, are unchanged and still need
a paused live create.
