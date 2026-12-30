# 2026-12-30 — Meta Advantage+ sales and leads (#1233)

**Creation** — `metaConfig.advantagePlus` asks for an Advantage+ sales or leads campaign, behind
`META_ADVANTAGE_PLUS_ENABLED` (off by default). It refuses settings Meta would not count as one, and records the state
Meta reports after the ad sets exist. The read stops after 10 seconds and never fails
the create. No request body changes. The response shape was read from live campaigns; no create was tried. See
[internal/platform/meta](../code/internal-platform-meta.md).
