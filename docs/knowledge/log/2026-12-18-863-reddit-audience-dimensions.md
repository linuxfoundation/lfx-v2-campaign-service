# 2026-12-18 — #863 Reddit audience: placement, region, DMA and interest

**Update** — `get-reddit-ads-audience` takes an optional `dimensions` query parameter (repeated,
1 to 3 distinct values from `gender`, `country`, `community`, `placement`, `region`, `dma`,
`interest`). Omitted, the read is unchanged: gender, country, community, in that order. Named, the
read requests those Reddit report breakdowns (`[CAMPAIGN_ID, PLACEMENT|REGION|DMA|INTEREST]`, the
dimension echoed in `fields`) and returns the buckets grouped in the request's order; the four new
values are held to the strict `audienceValueRE`. An empty, repeated or unknown value, or more than
3, is a fixed 400 before any credential is looked up. The four new dimensions are behind
`REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED` (exact `"true"`, chart default `"false"`): asked for
while it is off, the read is the "not supported" 400, before the scope lookup; the default three
are not gated by it. OS_TYPE is not offered: it is a `breakdowns` member but not a `fields` one.
The 3-dimension cap keeps the read at 3 × 8 campaigns = 24 reports, the insight allowance, held by
a compile-time check. The report guard's key now carries the ordered dimension list, so one
dimension set is never served another's cached result; the keyword read passes an empty variant.
See [Reddit Audience Insights](../architecture/audience-insights-reddit.md).
