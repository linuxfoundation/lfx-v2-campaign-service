# 2026-12-29 — Meta value bidding and minimum ROAS (#1187)

**Update** — `metaConfig.optimizationGoal` `VALUE` makes a Meta conversions ad set aim for the highest total
purchase value, and `metaConfig.minRoas` adds a floor on the return on ad spend, both behind
`META_VALUE_BIDDING_ENABLED` (off by default). `VALUE` is refused with a custom conversion, an event other
than `PURCHASE`, or a cost cap. See [internal/platform/meta](../code/internal-platform-meta.md).
