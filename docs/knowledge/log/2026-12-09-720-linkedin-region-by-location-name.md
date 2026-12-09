# 2026-12-09 — LinkedIn campaign region from the location name

**Fix** — The Region segment of a LinkedIn campaign name came from the first geo
target's URN, looked up in a 10-entry map (`linkedinGeoRegion`). Every other country,
and every city picked from LinkedIn's location search, was named `Global`, so a
Madrid event targeting Spain was reported as Global (#720, LinkedIn gap L4).

- `linkedinRegion` still reads the URN map first, so the ten countries keep their
  regions and existing names do not change.
- A URN outside it is named from the target's `label` (`linkedinLabelRegion`,
  `internal/platform/linkedin/name_region.go`): the whole name, else its last
  comma-separated part, in `linkedinCountryRegion`, the countries of self-serve's
  `BRIEF_GEO_REGION` (lfx-self-serve#6865) folded into NA / EMEA / APAC / India /
  LATAM. LATAM is new on LinkedIn; Meta, Reddit and Google already write it.
- A metropolitan area, a region name or no label stays `Global`.
- As before, the region comes from the request's geo targets, so a create whose
  first target was named Global and is now named by its region composes a
  different name. No fallback lookup of the Global name is added: a create left
  partial (group created, unconfirmed or pending) keeps its claim and answers
  "reconciliation required" rather than dispatching again, and looking the Global
  name up in an existing event group could bind another edition's campaign there,
  the reuse #721 removes.
