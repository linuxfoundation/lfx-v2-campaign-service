# 2026-12-30 — Meta Advantage+ sales and leads (#1233)

**Creation** — `metaConfig.advantagePlus` asks for an Advantage+ sales or leads campaign, behind
`META_ADVANTAGE_PLUS_ENABLED` (off by default). It refuses settings Meta would not count as one, and records the state
Meta reports after the ad sets exist. No request body changes. Not verified against a live ad account. See
[internal/platform/meta](../code/internal-platform-meta.md).
