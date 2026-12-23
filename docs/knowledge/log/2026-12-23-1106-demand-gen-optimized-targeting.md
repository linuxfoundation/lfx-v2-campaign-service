# 2026-12-23 — Demand Gen optimized targeting behind a flag (#1106)

**Update** — `googleAdsConfig.demandGenOptimizedTargeting: true` now sends
`optimizedTargetingEnabled: true` on every Demand Gen ad group (`demandgen.go`), with a step line
per ad group. It is gated by `GOOGLE_ADS_DEMAND_GEN_OPTIMIZED_TARGETING_ENABLED`, off by default,
and refused on every other channel. This is C16's second setting; the validateOnly probe on #1106
is still needed.

**Update** — The gate and step-line doc comments now sit on their own declarations.
