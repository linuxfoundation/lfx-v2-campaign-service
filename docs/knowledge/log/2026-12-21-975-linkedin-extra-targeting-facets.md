# 2026-12-21 — #975 LinkedIn age, gender and years-of-experience targeting at create

**Update** — `linkedInConfig.targeting` accepts three more facets at create, behind
`LINKEDIN_ADS_EXTRA_TARGETING_FACETS_ENABLED` (off by default): `ageRanges`
(`urn:li:ageRange:(18,24)`, `(25,34)`, `(35,54)`, `(55,2147483647)`), `genders`
(`urn:li:gender:FEMALE`, `urn:li:gender:MALE`) and `yearsOfExperienceRanges` (at most two of
`urn:li:yearsOfExperience:1` to `:12`). With the flag off, a create naming any of them is a 400
before a job exists. Without them, nothing changes.

LinkedIn ("Targeting Criteria Facet URNs") lists `ageRanges` and `genders` as include-only, and
says `yearsOfExperienceRanges` "Accepts up to 2 URNs to set a lower and upper limit"; both rules are
enforced. The docs give the years range as "1 to 12+ yrs." but no full value list.

The targeting update lever is not extended: `PrepareTargetingUpdate` still refuses the three as
unknown facets.

Not live-verified: none of the three has been sent to a live account yet.

Tests: `targeting_extra_facets_test.go` (value rules, wire facet URNs, update refusal) and
`linkedin_extra_targeting_facets_test.go` (gate, Dispatch refusal with no requests).
