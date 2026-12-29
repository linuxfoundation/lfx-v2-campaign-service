# 2026-12-29 — Meta results and cost per result (#1204)

**Update** — with `META_EXTENDED_METRICS_ENABLED` on, `get-campaign-metrics` and the brief-wide metrics read report
`results`, `result_indicator` and `cost_per_result_micros` (new attributes) for Meta, from two more fields of the Insights
request already made. Meta's reference does not describe their shape; it is from a read of the LF ad account on the same
day. No single count, as for a campaign with no results or an indicator of `mixed`, leaves them out. See
[internal/platform/meta](../code/internal-platform-meta.md).
