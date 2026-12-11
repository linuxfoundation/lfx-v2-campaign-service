# 2026-12-09 — One country-to-region table for Meta, Reddit and LinkedIn names

**Fix** — Meta's and Reddit's campaign names took their Region segment from the first
country through each client's own 22-country `geoToRegion`, so a Lisbon, Warsaw or
Dublin event was named `Global` (#726, cross-platform gap X2).

- New `internal/platform/nameregion`: one table of the countries of self-serve's
  `BRIEF_GEO_REGION`, folded into NA / EMEA / APAC / India / LATAM. `OfCodes` is the
  region of the first listed country, `Global` when none is.
- Meta's `buildCampaignName` and Reddit's create use `OfCodes`; their `geoToRegion`
  and `resolveRegion` are gone. A Madrid event targeting Spain is EMEA on both.
- LinkedIn's `linkedinCountryRegion` (#720) is replaced by `nameregion.OfName`, and
  its URN map now holds ISO codes (`linkedinGeoCountry`). Its names do not change.
- Countries the old maps listed keep their regions, so only `Global` names change.
  The name is not a create-time lookup key on Meta (`ReconcileByName` is never set)
  or Reddit (never looked up by name), so no retry in flight can be split by it.
