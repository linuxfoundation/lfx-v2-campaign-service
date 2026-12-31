# 2026-12-30 — A job result names the A/B variant the email dispatch created

**Update** — After staging a draft with an A/B test on, the operator could not tell from LFX One
whether variant B existed: the dispatch stashed the variant under `abTestVariant` in the campaign's
Result blob and raised a warning when it could not finish or confirm it, but a created variant was
reported nowhere. Found while closing the newsletter A/B gap (G13 of the email handover).

- `PlatformResult` gains `ab_test_variant_id`: variant B's HubSpot id, present only for the email
  channel when the dispatch created it. The orchestrator's `platformResult.ABTestVariantID` is read
  from the blob by `abTestVariantIDFromResult`, beside `hubspotURLFromResult`, on a fresh dispatch
  and on a reuse; `GetJob` decodes and lifts it like `hubspot_url`.
- `TestBriefService_GetJob_ABTestVariantID` and `TestABTestVariantIDFromResult` pin both hops.
  Generated code and the embedded OpenAPI documents regenerated.
- LFX One (self-serve) reads it to say, under the staged-draft message, whether variant B was
  created or HubSpot reported none.

Concepts updated: `code/internal-service.md`.
