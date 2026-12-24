# 2026-12-24 — #1159 More Meta optimization goals

**Update** — `metaConfig.optimizationGoal` takes REACH and IMPRESSIONS on traffic; REACH, IMPRESSIONS,
AD_RECALL_LIFT and THRUPLAY on awareness; LEAD_GENERATION and QUALITY_LEAD on leads with an Instant Form. Behind
`META_MORE_OPTIMIZATION_GOALS_ENABLED` (default off), apart from the older flag, which production already has on.
Requests without a new goal are unchanged.

Source: Meta's objective mapping table, read 2026-12-24. Not verified against a live ad account. See
[internal/platform/meta](../code/internal-platform-meta.md).
