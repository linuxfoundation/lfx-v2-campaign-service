# 2026-12-23 — Performance Max page feeds behind a flag (#1092)

**Update** — C11 part 2: a Performance Max create sends `performanceMaxPageFeed` as PAGE_FEED
assets in one asset set linked to the campaign, in one atomic `googleAds:mutate` before the asset
group, while `GOOGLE_ADS_PMAX_PAGE_FEEDS_ENABLED` is exactly `"true"` (default off; off, `Dispatch`
and `PreflightCreate` refuse the field naming the flag). Not yet probed. Concepts updated:
`code/internal-platform-googleads.md`, `code/internal-dispatch.md`, `kubernetes/deployment.md`.
