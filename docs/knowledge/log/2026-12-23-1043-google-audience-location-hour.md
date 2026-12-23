# 2026-12-23 — Google audience read: country, hour and day of week (#1043)

**Update** — `get-google-ads-audience` takes an optional, repeatable `dimensions` parameter. Omitted, it
reads age, gender and device exactly as before. Named, it reads those breakdowns in order, which
adds `country` (`geographic_view.country_criterion_id`), `hour` (`segments.hour` on `campaign`)
and `day_of_week` (`segments.day_of_week` on `campaign`). An unknown or repeated value (an empty `dimensions=` arrives as one empty value) is
400 before Google is contacted. Read-only, no flag. Google brief item C23. See
`internal/platform/googleads/keywords.go` (`GetAudienceInsights`).
