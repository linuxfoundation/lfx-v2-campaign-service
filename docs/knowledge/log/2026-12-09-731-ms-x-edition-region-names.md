# 2026-12-09 — Microsoft and X campaign names carry the edition year, region and objective

**Fix** — Microsoft Ads names carried no region and no edition year, and X names no edition year
and a fixed `Awareness` objective (#731; gaps MS4 and TW1 of the Microsoft/X brief; #729 had
already given X its region).

- The edition-year rule moved to `internal/platform/nameedition` (LinkedIn's `editionEventName`
  delegates to it), and the dispatcher's `linkedinEditionYear` is now `briefEditionYear`, passed
  to the Microsoft and X clients as `CampaignInput.EditionYear`.
- Microsoft: `LFX | Search Campaign | <project> | <event [year]> [| <stage>] [| <suffix>] |
  <region>`, the region (`nameregion.OfCodes`) appended last so no segment moves. The find-first
  checks the current name, the name under every other region, then the pre-#731 name, in one
  account read (`findCampaignByNames`).
- X: the Event segment carries the year and the Objective segment is `Traffic`, or `Conversions`
  for `WEBSITE_CONVERSIONS`. `twitterCampaignNameFallbacks` now starts with the other objective
  word, then the pre-#731 name.
- A name only these additions push past the platform's length limit keeps its pre-#731 shape.
- Still split on a retry: an X retry whose first country moved region (as since #728).
