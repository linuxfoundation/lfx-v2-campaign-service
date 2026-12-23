# 2026-12-23 — Performance Max age exclusions behind a flag (#1010)

**Update** — C10: a Performance Max create sends `excludedAgeRanges` as negative `ageRange`
campaign criteria in its Step 4 batch while `GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED` is exactly
`"true"` (default off; off, they are refused naming the flag, before the budget). Excluding every
age range, `UNDETERMINED` included, is refused. Gender exclusions stay refused on PMax (probe listed
on #1010) and household income is not built. Concepts updated: `code/internal-platform-googleads.md`,
`code/internal-dispatch.md`, `kubernetes/deployment.md`.
