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

**Fix** — review round: `truncated` from the 10-page cap is documented as location-only (an
interest list still paging there is a 503); Reddit names and regions are refused only for control
characters, checked before trimming; a geolocation next page must keep `country` and
`cities_search` and add no `postal_code`; an explicitly empty `query`, `country` or `limit` is a
400; the query's 1-100 characters and the default limit of 25 are applied after decoding, so a
padded query is accepted and an explicit `limit=0` is still refused; concurrent interest-cache
misses share one Reddit walk; the flag is checked before any backend is resolved; and the 10/20
second deadline is documented as the whole search's budget.

**Fix** — second review round: a query string with an invalid percent escape is a 400 on this
route instead of a silently dropped parameter; a failed shared interest walk is no longer handed
to concurrent callers, who read with their own credential; each interest walk records its upstream
outcome once, when it returns, whichever caller started it; a bad geolocation continuation on the
10th page fails the read instead of reading as truncated; and the concurrency test can no longer
hang its stub server on a failed assertion.

**Fix** — third review round: the malformed-query 400 is the route's typed `BadRequestError`,
written by its generated error encoder; a waiter falls back to its own interest read only when
the shared walk failed on the starting caller's credential (token refused, 401 or 403), and
returns any other shared failure as-is; a geolocation continuation on the 10th page that repeats
an earlier page fails the read instead of reading as truncated; and a name with no visible
character (a lone zero-width joiner) is refused.

**Fix** — fourth review round: an explicitly empty `query`, `country` or `limit` is now the
route's typed `BadRequestError` (with `code`) like a malformed escape, so the generated client
decodes it; `NormalizeTargetingSearch` refuses a control character in the query as sent, before
trimming; a checked walk recognizes a repeated page with its query parameters reordered; the
shared-walk tests wait on a test hook until every caller has registered with the singleflight
instead of sleeping; and the concept doc records the known limit that a connection with no
selected ad account is refused although the taxonomy reads do not use the account.

**Fix** — fifth review round: a waiter falls back to its own interest read only on a refused token
or a 401 (a 403 is shared, since the cached token is kept and would be refused again); names are
matched and sorted with Unicode case folding (`textfold.Key`), so final and medial sigma match;
a name of only variation selectors is refused; a DMA row whose `dma` field disagrees with its id
is refused; and the docs note that sub-country ids still need `REDDIT_SUBCOUNTRY_GEO_ENABLED` or
`REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED` before those pickers are exposed.

**Fix** — the cities_search pass keeps only city rows; the docs now say a 403 on the shared
interest read is shared (only a refused token or a 401 sends a waiter to its own read), that
`truncated` covers the `limit` cut for interests too, and that create-time interest checks need
`REDDIT_TARGETING_RESOLUTION_ENABLED`.

**Fix** — a name of only default-ignorable characters (such as U+034F) counts as invisible; a
failed cities_search read names Reddit's numeric status or a timeout, still without the query or
path; and the docs say Reddit can still refuse an interest id at ad-group create, which retries
without interests, even with `REDDIT_TARGETING_RESOLUTION_ENABLED` on.
