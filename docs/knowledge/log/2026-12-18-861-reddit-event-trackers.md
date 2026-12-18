# 2026-12-18 — #861 Reddit third-party event trackers

**Update** — `redditConfig.eventTrackers` (`[{type, url}]`, at most 10) are sent as the
`event_trackers` of every ad the create makes: CLICK or VIEW, absolute https URLs with no
credentials. Behind `REDDIT_EVENT_TRACKERS_ENABLED` (chart default `"false"`): set while the flag is
off, null, empty or malformed, it is the synchronous 400 from `PreflightCreate`, re-checked at
dispatch. Before any write the client reads `GET /third_party_trackers` and refuses a tracker whose
host is not a domain Reddit accepts for its type. The config snapshot keeps each tracker's type and
only its URL's scheme and host.

**Why** — created ads carried no third-party measurement (Reddit queue D14).
