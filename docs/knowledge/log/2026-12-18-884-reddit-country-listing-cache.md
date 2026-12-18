# 2026-12-18 — Reddit targeting search: country listing cache (#884)

**Update** — `search-reddit-ads-targeting` now caches each country's `GET /targeting/geolocations`
listing for 10 minutes per replica, after credential resolution, with concurrent misses of one
country sharing one walk, the same way the interest list has been cached since #870
(`sharedRedditTaxonomyRead` in `internal/dispatch/reddit_targeting_search.go` now serves both). A
location search with a query is one Reddit read, the `cities_search`, while its country's listing
is cached, instead of two per keystroke, so the picker spends less of the Targeting Taxonomy quota
that creates share. A listing cut at its page cap is answered but not cached. Every Reddit read of
the search now records itself through the context recorder, so the searcher always reports
`called=false`. A per-replica bound on picker traffic is left as a follow-up; see
[Reddit Targeting Search](../architecture/reddit-targeting-search.md).
