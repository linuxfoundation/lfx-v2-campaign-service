# 2026-12-29 — #1196 Reddit cost cap is refused on conversions campaigns

**Fix** — `redditConfig.bidding.strategy` `"costCap"` with objective `conversions`, or with no objective
(conversions is the default), is now the synchronous 400 `invalid campaign config:
redditConfig.bidding: ...`, and is refused again at dispatch before any Reddit call. A paused prod
create on campaign-service 1.0.80 showed that Reddit does not support it under campaign budget
optimization, which a cost cap always uses here. It is the counterpart of #1192.

The same checks accepted a target cost on conversions and a cost cap on traffic. Neither strategy has
been tried on awareness.
