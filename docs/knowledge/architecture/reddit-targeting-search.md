---
type: "Architecture Doc"
title: "Reddit Targeting Search"
description: "The Reddit create form's location and interest picker (#870): search-reddit-ads-targeting reads Reddit Ads API v3 GET /targeting/geolocations for a country (twice with a query: the country listing, whose regions and DMAs are matched by name here, and cities_search for cities) and GET /targeting/interests (cached 10 minutes), returns the ids the create takes, never postal codes, fails closed on any answer it cannot believe, and is a campaign_manager read off unless REDDIT_TARGETING_LOOKUP_ENABLED."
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
* `limit` — 1-100, default 25.

A bad parameter is a 400 before any credential is resolved or Reddit is called. The rules live
once, in `reddit.NormalizeTargetingSearch`, which the service and the dispatcher both apply.

## Upstream calls

| Request | Reddit calls |
| --- | --- |
| `location`, no query | 1: `GET /targeting/geolocations?country=CC` |
| `location`, with query | 2: the same listing, then `?country=CC&cities_search=<query>` |
| `interest` | 0 or 1: `GET /targeting/interests`, once per 10 minutes per replica |

Reddit has no region-name search, so with a query the listing's country, regions and DMAs whose
name contains the query are kept here, in Reddit's order, then the cities Reddit matched; the two
are de-duplicated by id. `postal_code` is never sent, and an entry with `postal_code` set or a
postal-shaped id (`US-90210`) is dropped. The interest list is not scoped to an ad account, so it
is one cache entry for every caller, kept for 10 minutes after a successful read (a failed read is
not cached), and filtered and sorted (name ignoring case, then id) locally. The cache sits after
credential resolution, so a project with no usable connection is still refused.

## Answer

`type`, `options` (`id`, `name`; for locations also `kind` — `country`, `region`, `dma` or
`city`, read from the id's shape with `subcountry_geo.go`'s patterns — `country`, and Reddit's
optional `region` and `dma`), `option_count` and `truncated` (more matched than `limit`, or a
geolocation read still paging at its 10-page cap).

## Trust boundary

Every Reddit body is checked with `identityjson` (a duplicated key is refused, not resolved
last-wins). An id that is not a country, region, DMA or city id of the country asked for (or, for
interests, 1-64 letters, digits and underscores), a repeated id, a blank name, one over 200
characters or with a non-printable character, a `country` field that disagrees with the id, or a
DMA outside 1-999 fails the whole read with `ErrTargetingListMalformed`: a 503 with nothing
partial and no Reddit text. The query is never logged or echoed: the cities_search request path
carries it, so a failed cities read returns an error with fixed text that still unwraps to the
client error for classification.

## Gate and authorization

Off (400 "targeting search is not supported for this platform") unless
`REDDIT_TARGETING_LOOKUP_ENABLED` is exactly `"true"`; the chart sets `"false"` until a live read
confirms the shapes, which come from Reddit's public v3 OpenAPI document. The answer is Reddit's own
taxonomy, the same for every token, so like the Meta targeting search the route is in the gateway's
`project-api` rule (`campaign_manager`), not `marketing-ops-api`, and credentials resolve as for a
create (the project's own Reddit connection, or the LF system account). As for the other Reddit
picker reads, the resolved connection must have an ad account selected.
