# 2026-12-23 — Google Ads: change a live campaign's locations (#1060)

**Update** — A new read, `get-google-locations`, and a new lever, `update-google-locations`
(`GET`/`PUT …/campaigns/{id}/google-locations`), read and set a live Google Ads campaign's targeted and
excluded locations (C18 / G30, location step). The lever reads the current criteria and sends what to
remove and what to create in one `campaignCriteria:mutate`, then re-reads; it refuses a change that
leaves no location, and Demand Gen (locations on the ad group). Entries follow the create path's geo
rules. An absent `excluded_geo_targets` keeps the exclusions; `clear_excluded_geo_targets: true` (or `[]`
over raw HTTP, since the generated client drops an empty list) clears them. Languages and radius targets are left alone. A paused location is refused, and the change holds the
campaign's write claim from its read to its re-read. Gated by the new
`GOOGLE_ADS_LOCATION_UPDATE_ENABLED` (default `"false"`). Not probed live.
