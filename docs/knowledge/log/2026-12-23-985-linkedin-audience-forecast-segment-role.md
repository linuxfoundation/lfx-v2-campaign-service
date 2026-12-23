# 2026-12-23 — LinkedIn audience forecast: segment role and repeated keys (#985)

**Fix** — PR review of cs#992 (Greptile). Ad segment facets (`audienceMatchingSegments`,
`dynamicSegments`) name resources on the LinkedIn ad account, which the create admits only for
`global_marketing_ops` (`LinkedInMarketingOpsInputs`); the forecast now applies the same
fail-closed check before any credential is resolved (403 on a denial, 503 when the role cannot be
checked), so a foundation's executive director cannot read the size of another foundation's
segment through the shared LF credential. `ConnectionService` gains `SetMarketingOpsChecker`,
wired by the container. The audienceCounts answer is also refused when a key repeats
(`identityjson.Check`), so `{"total":48000,"total":0}` is an error rather than "under 300". See
[internal/service](../code/internal-service.md).
