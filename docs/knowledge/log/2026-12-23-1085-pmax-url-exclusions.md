# 2026-12-23 — Performance Max URL exclusions behind a flag (#1085)

**Update** — C11 part 1: a Performance Max create with final URL expansion on sends
`performanceMaxUrlExclusions` as negative `webpage` campaign criteria in its Step 4 batch while
`GOOGLE_ADS_PMAX_URL_EXCLUSIONS_ENABLED` is exactly `"true"` (default off; off, `Dispatch` and
`PreflightCreate` refuse the field naming the flag). Refused off PMax and with expansion off. Not
yet probed. Page feeds are part 2. Concepts updated: `code/internal-platform-googleads.md`,
`code/internal-dispatch.md`, `kubernetes/deployment.md`.
