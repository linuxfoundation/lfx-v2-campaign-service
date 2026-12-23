# 2026-12-23 — LinkedIn audience size before create (#985)

**Update** — `POST /projects/{id}/linkedin-ads/audience-forecast` (`forecast-linkedin-ads-audience`)
answers how many LinkedIn members the targeting a create would send matches, before anything is
created (LinkedIn brief LC11). The body is `linkedInConfig`'s targeting fields (`geo_targets`,
`location_facet`, `targeting`, `employer_exclusions`), checked by the create's own pre-flight, so
the forecast refuses targeting the create refuses, with the same sentence (400). One read-only
`GET /rest/audienceCounts?q=targetingCriteriaV2` follows, with the criteria built by the create's
`customTargetingCriteria` plus the en_US interface locale the create's campaign locale implies. LinkedIn reports under 300 members as 0, which is answered
`below_minimum: true` with no `audience_count`. `campaign_manager`, like the create. Gated by
`LINKEDIN_ADS_AUDIENCE_FORECAST_ENABLED`, default `"false"` (400 while off), until one live read
passes. The suggested bid (`adBudgetPricing`) follows in a second PR. See
[internal/platform/linkedin](../code/internal-platform-linkedin.md).
