# 2026-12-23 — Google segments in the Demand Gen demographic Audience behind a flag (#974)

**Update** — C28: `demandGenDemographics` and `demandGenAdGroups[].demographics` take
`userInterests`, `lifeEvents` and `detailedDemographics`, sent as the `userInterest`, `lifeEvent`
and `detailedDemographic` arms of the Audience's `audienceSegments` dimension, while
`GOOGLE_ADS_DG_AUDIENCE_SEGMENTS_ENABLED` is exactly `"true"` (default off). Each must be on the
campaign's own account; a plan without them keeps its bytes and name hash. Not marketing-ops gated
(Google reference data). Not probed; the probe is listed on #974. Concepts updated:
`code/internal-platform-googleads.md`, `code/internal-dispatch.md`, `kubernetes/deployment.md`.
