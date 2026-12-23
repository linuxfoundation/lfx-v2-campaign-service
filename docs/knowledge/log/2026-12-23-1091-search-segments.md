# 2026-12-23 — Affinity, in-market and custom segments on Search behind a flag (#1091)

**Update** — C26: while `GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED` is exactly `"true"` (default off), a
Search create's `audienceSegments` (and `adGroups[].audienceSegments`) also take
`customers/{id}/userInterests/{id}` (affinity, in-market) and `customers/{id}/customAudiences/{id}`
(custom segments), observed on the ad group like user lists. Off, they are refused as before, and
the refusal now names the flag. Not probed; the probe is listed on #1091. Concepts updated:
`code/internal-platform-googleads.md`, `code/internal-dispatch.md`, `kubernetes/deployment.md`.
