# 2026-12-18 — #865 Reddit sub-country exclusions

**Update** — `redditConfig.excludedSubCountryGeoTargets` (at most 50) takes Reddit region
(`US-CA`), city (`CA:6167865`) and DMA (`662`) ids to exclude inside a country the create targets as
a whole (`geoTargets`, or the `US` default). They are sent in the ad group's
`targeting.excluded_geolocations` after the country exclusions. A bare country, an id also in
`subCountryGeoTargets`, an id inside an excluded country, or one inside a country the create does not
target as a whole (including one reached only through `subCountryGeoTargets`) is refused. Behind
`REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED` (chart default `"false"`): set while the flag is off, null,
empty, mistyped or a case variant of the key, it is the synchronous 400 from `PreflightCreate`,
re-checked at dispatch. Before any write the ids are confirmed in the same single
`geolocations_validations` read as `subCountryGeoTargets` (`ValidateGeolocations`).

**Why** — Reddit creates could exclude whole countries only.
