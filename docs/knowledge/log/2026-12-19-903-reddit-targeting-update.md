# 2026-12-19 — Reddit targeting update (#903)

**Update** — `update-campaign-targeting` (`PATCH …/campaigns/{campaign_id}/targeting`) now serves Reddit
as well as LinkedIn, through a new `reddit_targeting` body member (`communities`, `interests`,
`geolocations`, `excluded_geolocations`) sent instead of LinkedIn's `targeting` and `geo_targets`, which
are no longer required by the schema but still required for a LinkedIn campaign. Each named member
replaces that member on Reddit: communities and interests on the subreddit ad group (or the single ad
group), geography on every recorded ad group, each by one whole-targeting PATCH that sends every other
member back as read, under the keyword levers' per-ad-group lock, then confirmed by a re-read.
Refused before any write: request rules and create's geography rules (400); adopted, archived or
deleted, an ad group gone or under another campaign, communities with no subreddit ad group (409). A
failure after one ad group was written is a 503 "partially applied". Gated by the new
`REDDIT_TARGETING_UPDATE_ENABLED` (default `"false"`); not probed live. `get-campaign-targeting` stays
LinkedIn-only. See [internal/dispatch](../code/internal-dispatch.md) and
[internal/platform/reddit](../code/internal-platform-reddit.md).
