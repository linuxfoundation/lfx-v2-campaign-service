# 2026-12-17 — Display age/gender exclusions on the ad group; optional optimized targeting; PMax URL expansion opt-in (#829, #830)

**Update** — Three Google Ads create changes, each defaulting to what a create sent before:

- **#829.** A Display campaign's `excludedAgeRanges` and `excludedGenders` are now negative
  ad-group criteria on every Display ad group, in the same `adGroupCriteria:mutate` as the
  income and parental-status exclusions, instead of campaign criteria. The campaign-level shape
  had never been probed on Display; the ad-group one is documented and a negative `ageRange`
  passed the #499 probe. Their ids move from `targetingCriterionIds` to
  `adGroupDemographicCriteriaIds`. Search and Video are unchanged.
- **#830, Display.** The new `googleAdsConfig.displayOptimizedTargeting` sends
  `optimizedTargetingEnabled: true` on every Display ad group. Omitted, nothing is sent, as
  before (a read-back of three LFX Display ad groups showed it off). An explicit `false` on
  every create was the first plan; it waits on a validateOnly probe, because a refusal would
  break every Display create.
- **#830, Performance Max (G7).** The new `googleAdsConfig.performanceMaxFinalUrlExpansion`
  sends `OPTED_IN` for final-URL expansion; omitted keeps `OPTED_OUT`. Opted in, the step says
  so and the "turn it OFF" hedge on duplicate/ambiguous arms is dropped.

Either new field set true on another channel is refused at preflight. The request shapes are
not yet confirmed by a validateOnly probe. See `code/internal-platform-googleads.md` and
`docs/api-catalog.md`.
