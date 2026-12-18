---
type: "Architecture Doc"
title: "Reddit Targeting Search"
description: "The Reddit create form's location and interest picker (#870): search-reddit-ads-targeting reads Reddit Ads API v3 GET /targeting/geolocations for a country (the country listing, cached 10 minutes per country, whose regions and DMAs are matched by name here, and with a query cities_search for cities) and GET /targeting/interests (cached 10 minutes), returns the ids the create takes, never postal codes, fails closed on any answer it cannot believe, and is a campaign_manager read off unless REDDIT_TARGETING_LOOKUP_ENABLED."
resource: "internal/dispatch/reddit_targeting_search.go"
---

# Reddit Targeting Search

Before #870 a Reddit create's `redditConfig.subCountryGeoTargets`,
`excludedSubCountryGeoTargets` and `interests` had to be typed as Reddit ids (`US-VA`,
`CA:6167865`, `662`, `technology_v3`). `GET /projects/{project_id}/reddit-ads/targeting-search`
(`search-reddit-ads-targeting`) lets Self Serve search them by name instead. It is the Reddit
sibling of `search-meta-targeting-options` and LinkedIn's targeting typeahead.

## Request

* `type` — `location` or `interest` (required).
* `country` — ISO 3166-1 alpha-2, any case; required for `location`, refused for `interest`.
* `query` — optional; 1-100 characters after trimming, no control characters; matched against
  names ignoring case.
* `limit` — 1-100, 25 when omitted. The design declares no `Default()` (Goa would make the field
  a non-pointer), and no length on `query` (Goa would count the padding): the service applies both.

An explicitly empty `query=`, `country=` or `limit=` is a 400 naming the parameter
(`refuseEmptyQueryParamsTyped` in `cmd/campaign-service/empty_query.go`); the generated decoder
alone reads it as omitted. A query string with an invalid percent escape (`query=%zz`) is a 400
with fixed text (`refuseMalformedQuery`, applied outermost). Both wrap this route only, and both
write the route's typed `BadRequestError` (with `code`) through its generated error encoder, so the
generated client reads them like any other 400: `r.URL.Query()` would drop the bad parameter silently and run an unfiltered
or default-limit search. A bad parameter is a 400 before any credential is resolved or Reddit is called. The
rules live once, in `reddit.NormalizeTargetingSearch`, which the service and the dispatcher both
apply; control characters are refused on the query as sent (so `"Boston\n"` is refused even by a
caller that bypasses HTTP), its 1-100 characters are counted after trimming, and an explicit limit
of 0 is refused, never read as the default.

## Upstream calls

| Request | Reddit calls |
| --- | --- |
| `location`, no query | 0 or 1: `GET /targeting/geolocations?country=CC`, once per 10 minutes per country per replica |
| `location`, with query | 1 or 2: the same listing (0 or 1, as above), then `?country=CC&cities_search=<query>` |
| `interest` | 0 or 1: `GET /targeting/interests`, once per 10 minutes per replica |

Reddit has no region-name search, so with a query the listing's country, regions and DMAs whose
name contains the query are kept here, in Reddit's order, then only the city rows of the
cities_search answer (any other row it returns is ignored, so it never takes a slot ahead of a
city); the two are de-duplicated by id. `postal_code` is never sent, and an entry with `postal_code` set or a
postal-shaped id (`US-90210`) is dropped. The interest list is not scoped to an ad account, so it
is one cache entry for every caller, kept for 10 minutes after a successful read (a failed read is
not cached), and filtered and sorted (name ignoring case, then id) locally. "Ignoring case" is
Unicode simple case folding (`textfold.Key`), for matching and sorting alike, so `ΡΌΔΟΣ` finds
`Ρόδος` (lowering would keep final and medial sigma apart). The cache sits after
credential resolution, so a project with no usable connection is still refused. Concurrent misses
share one walk (`singleflight`, rechecking the cache first); the walk runs detached from the
starting caller's cancellation with its own 10-second bound, and a caller whose deadline passes
stops waiting. Success is shared, and so is a failure that is Reddit's or the answer's (a 429, a
5xx, a malformed list): retrying it with another credential would only add load. A failure of the
starting caller's credential (its token refused, or a 401; a 403 is shared, because the client keeps the cached token and a
waiter on the same connection would only repeat it) is not: a caller whose joined walk
failed that way reads the list itself with its own client and caches it. Each walk
records its upstream outcome and duration once, when it returns, through a recorder the
orchestrator puts on the context (`service.UpstreamCallRecorderFrom`), so a walk that succeeds
after its starting caller gave up is recorded as a success.

Each country's listing (no `cities_search`) is cached the same way (#884): one entry per country
(an ISO 3166-1 code, so the cache is bounded), kept for 10 minutes after a successful read, after
credential resolution, with concurrent misses of one country sharing one walk and the same
credential-failure fallback. Before #884 every keystroke of a location query re-read the listing
before its `cities_search` read, so typing spent two requests of Reddit's Targeting Taxonomy quota
(100 a minute per credential, shared with the interest reads a create's interest resolution
makes) where one is needed; on the shared LF system connection heavy typeahead could crowd out
creates. A listing still paging at its cap is answered (`truncated`) but not cached, so a later
search reads it again rather than serving the cut for 10 minutes. The `cities_search` read is not
cached: its key would be the operator's free text. It records itself through the same recorder,
so the searcher reports `called=false` for every search and the orchestrator records each Reddit
read exactly once. A stale region or DMA id picked from a cached listing is still checked by the
create's geolocations validation when the sub-country gates send it.

Known limit: the picker's own traffic is not bounded beyond these caches. A `cities_search` read
per query still spends the shared quota; a per-replica bound on picker reads, leaving room for
creates, is a follow-up should the typeahead's volume need one.

Each read follows `pagination.next_url` for at most 10 pages. A geolocation next page must keep the
first request's `country` and `cities_search` exactly and carry no `postal_code`, or the read fails
(`ErrTargetingListMalformed`, fixed text); that check, and the check that the continuation does
not repeat an earlier page (compared with the query re-encoded, so a reordered repeat is still
one), also run on the continuation the cap stops short of, so a bad or
cyclic one on page 10 is a failure (503), not a truncation. A geolocation read still paging at the cap returns what
it read with `truncated` set; an interest list still paging there fails the read (503), because a
cut list would be cached for 10 minutes. A cut geolocation listing is answered but not cached
(#884).

## Answer

`type`, `options` (`id`, `name`; for locations also `kind` — `country`, `region`, `dma` or
`city`, read from the id's shape with `subcountry_geo.go`'s patterns — `country`, and Reddit's
optional `region` and `dma`), `option_count` and `truncated` (more matched than `limit`, for both
types; for locations only, also a geolocation read still paging at its 10-page cap — an interest
list still paging at the cap fails the read instead).

## Trust boundary

Every Reddit body is checked with `identityjson` (a duplicated key is refused, not resolved
last-wins). An id that is not a country, region, DMA or city id of the country asked for (or, for
interests, 1-64 letters, digits and underscores), a repeated id, a name with no visible character
(blank, or only spaces, format characters and variation selectors, such as a lone zero-width
joiner or U+FE0F), a DMA row whose `dma` field names another market than its id, a name or region
over 200 characters or holding a control character (checked on Reddit's raw value, before
trimming; other format characters such as a no-break space or a soft hyphen are ordinary text
inside a visible name),
a geolocation next page that changes the filters, a `country` field that disagrees with the id, or a
DMA outside 1-999 fails the whole read with `ErrTargetingListMalformed`: a 503 with nothing
partial and no Reddit text. The query is never logged or echoed: the cities_search request path
carries it, so a failed cities read returns an error with fixed text that still unwraps to the
client error for classification.

## Budget

One deadline covers the whole search, credential resolution and every Reddit read included: 10
seconds, or 20 for a location search with a query (two reads in sequence).

## Gate and authorization

Off (400 "targeting search is not supported for this platform") unless
`REDDIT_TARGETING_LOOKUP_ENABLED` is exactly `"true"`, checked by the service before any backend is
resolved and again by the dispatcher; the chart sets `"false"` until a live read
confirms the shapes, which come from Reddit's public v3 OpenAPI document. The answer is Reddit's own
taxonomy, the same for every token, so like the Meta targeting search the route is in the gateway's
`project-api` rule (`campaign_manager`), not `marketing-ops-api`, and credentials resolve as for a
create (the project's own Reddit connection, or the LF system account). As for the other Reddit
picker reads, the resolved connection must have an ad account selected.

The picker only finds ids; it does not make them usable. A region, city or DMA id it offers is
still refused by the create unless the deployment's sub-country gates are on:
`REDDIT_SUBCOUNTRY_GEO_ENABLED` for `redditConfig.subCountryGeoTargets` and
`REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED` for `excludedSubCountryGeoTargets`
(`internal/dispatch/reddit_subcountry_geo.go`, `reddit_subcountry_exclusions.go`). Self Serve
should expose the inclusion and exclusion pickers for sub-country locations only where those gates
are on; a whole-country id for `geoTargets` needs neither. An interest id picked from the cached
list is checked against Reddit at create only when `REDDIT_TARGETING_RESOLUTION_ENABLED` turns the
create's interest resolution on (chart default off); without it a stale id is sent as given, so a
deployment that needs stale picks to fail closed enables that flag with this one. Even then Reddit
can refuse an id when the ad group is created, and the create retries that ad group without
interests, so the flag narrows, but does not remove, the chance of broader targeting than picked.

Known limit: because the lookup resolves the connection as a create does, a Reddit connection
with no selected ad account is refused, even though neither taxonomy request
(`/targeting/geolocations`, `/targeting/interests`) uses the account id. An account-less client
path would be added only if a caller needs the targeting search before choosing an account.
