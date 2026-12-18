# 2026-12-17 — googleads: Display and Demand Gen geo gate, Display account-goals warning (#812, #813)

**Fix** — Two reach and spend guards on Google's network channels.

- #812: `ToggleStatus` refuses ACTIVATE on a Display or Demand Gen campaign whose row shows nothing
  bounding where it serves (`googleAdsGeoActivationGate`). Display and Demand Gen creates now
  record `PositiveGeoCriterionIDs` (targeted locations and radius targets, not exclusions; empty
  when no geo was asked), and
  that record decides first and alone, so a config edit through UpdateCampaign can neither clear
  nor lock out the gate. A row without it falls back to its config snapshot: no `geoTargets` key
  passes on a row created before 2026-09-01 and is otherwise refused (fail closed: its recorded
  criteria include exclusions, so they cannot show targeting; saving the locations again lets the
  config decide); a
  recorded snapshot refuses when no positive target was asked, or when one was asked and no
  criterion was recorded. `TestGoogleAdsGeoActivationGate_DecisionTable` pins every combination.
  PAUSE is untouched. Untargeted creates on both channels also carry a warning step line, and
  the same text in `CampaignResult.Warnings`, which job polling publishes as
  `PlatformResult.warnings` (`platformWarningsFromResult`, renamed from the HubSpot-only name).
  The refusal wraps `domain.ErrCampaignNoLocationTargeting`, which the status toggle maps to its own
  409 message, and `docs/api-catalog.md` states the rule.
- #813: a Display create bidding toward conversions with no conversion action gets a step-line (and `Warnings`)
  warning that it bids toward the shared ad account's goals. Not a refusal, because the self-serve
  event brief only seeds a conversion action for marketing ops.
