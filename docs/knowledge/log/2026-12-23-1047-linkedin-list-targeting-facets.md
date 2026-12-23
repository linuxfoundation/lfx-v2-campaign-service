# 2026-12-23 — LinkedIn list-based targeting facets (#1047)

**Update** — `linkedInConfig.targeting` and the targeting update lever accept `memberBehaviors`,
`buyerGroups`, `companyCategory` and `growthRate` behind `LINKEDIN_ADS_LIST_TARGETING_FACETS_ENABLED`
(chart default `"false"`); off, naming one is refused with a 400 before anything is sent. The
targeting-entities read lists all four from LinkedIn's `q=adTargetingFacet` finder, `query`
optional. `revenue` waits for a probe. LC9, part 2. See
[internal/dispatch](../code/internal-dispatch.md) and
[internal/platform/linkedin](../code/internal-platform-linkedin.md).
