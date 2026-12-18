# 2026-12-18 — #870 Reddit targeting search: locations and interests by name

**Update** — `GET /projects/{project_id}/reddit-ads/targeting-search` (`search-reddit-ads-targeting`)
lets the Reddit create form search locations (`type=location`, a `country`, an optional `query`)
and interests (`type=interest`, an optional `query`) instead of typing Reddit ids. Locations read
Reddit `GET /targeting/geolocations` once for the country listing and, with a query, once more with
`cities_search`; regions and DMAs are matched by name here because Reddit has no region search.
Postal codes are never sent or returned. Interests read `GET /targeting/interests` once per 10
minutes per replica. Every answer is checked before use and an untrustworthy one is a 503 with
nothing partial. A `campaign_manager` read (gateway `project-api` rule), off (400 "not supported")
until `REDDIT_TARGETING_LOOKUP_ENABLED` (chart `"false"`) is turned on after a live read. See
[Reddit Targeting Search](../architecture/reddit-targeting-search.md).

**Fix** — a failed `cities_search` read no longer quotes the request path (and with it the
operator's query) in its error, so the query stays out of the upstream-failure log line.
