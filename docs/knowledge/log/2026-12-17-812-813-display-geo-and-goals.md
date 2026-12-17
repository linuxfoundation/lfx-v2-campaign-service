# 2026-12-17 — googleads: Display and Demand Gen geo gate, Display account-goals warning (#812, #813)

**Fix** — Two reach and spend guards on Google's network channels.

- #812: `ToggleStatus` refuses ACTIVATE on a Display or Demand Gen campaign whose config snapshot
  asked for no positive location or proximity target, or asked for one that the result never
  recorded (`googleAdsGeoActivationGate`). A snapshot with no `geoTargets` key passes only on a row
  created before 2026-09-01; on a newer one (a snapshot rewritten through UpdateCampaign) the
  Result's positive location criteria (`PositiveGeoCriterionIDs`, new on Display and Demand Gen)
  decide, so an update cannot clear the gate; a row recorded before that field falls back to any
  recorded location criterion. PAUSE is untouched. Untargeted
  creates on both channels also carry a warning step line.
  The refusal wraps `domain.ErrCampaignNoLocationTargeting`, which the status toggle maps to its own
  409 message, and `docs/api-catalog.md` states the rule.
- #813: a Display create bidding toward conversions with no conversion action gets a step-line
  warning that it bids toward the shared ad account's goals. Not a refusal, because the self-serve
  event brief only seeds a conversion action for marketing ops.
