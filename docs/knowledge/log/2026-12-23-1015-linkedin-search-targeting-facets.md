# 2026-12-23 — LinkedIn search-based targeting facets (#1015)

**Update** — `linkedInConfig.targeting` and the targeting update lever accept `schools`, `degrees`,
`fieldsOfStudy`, `titlesPast`, `employersPast` and `followedCompanies` behind
`LINKEDIN_ADS_SEARCH_TARGETING_FACETS_ENABLED` (chart default `"false"`); off, naming one is
refused with a 400 before anything is sent. The targeting typeahead serves all six. Included
`titlesPast` and `employersPast` follow the `titles` and `employers` combination rules. LC9, part
1. See [internal/dispatch](../code/internal-dispatch.md) and
[internal/platform/linkedin](../code/internal-platform-linkedin.md).
