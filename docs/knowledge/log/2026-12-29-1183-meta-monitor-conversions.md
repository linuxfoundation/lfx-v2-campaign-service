# 2026-12-29 — Meta conversions in the account monitor (#1183)

**Update** — Behind `META_MONITOR_CONVERSIONS_ENABLED` (chart default `"false"`), each Meta monitor
row and the totals carry `conversions`. One ad set read names the result a campaign is optimized for
and one campaign-level Insights read counts it, over the same days as the spend.

**Why** — the metrics read of one campaign already counted conversions, from the event its create
result recorded. The monitor also lists campaigns made outside LFX, which have no such record, so the
result comes from the live ad sets instead. The monitor's own reads are unchanged: both new requests
are separate and best-effort, so a slow or malformed answer costs only the conversions.

A campaign whose ad sets want different results reports none: adding purchases to leads has no
meaning. The existing "clicks but 0 conversions" item can now fire for Meta, so its advice names the
Instant Form as well as the pixel.

**Not verified** — the action types against a live account. Compare one live monitor read with Ads
Manager before the flag goes on.
