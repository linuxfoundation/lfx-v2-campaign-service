# 2026-12-19 — Reddit targeting readback (#912)

**Update** — `get-campaign-targeting` (`GET …/campaigns/{campaign_id}/targeting`) now serves Reddit:
a Reddit row answers a new `reddit_targeting` member with the four members #903's update writes —
`communities` and `interests` from the subreddit ad group (or the single ad group), `geolocations`
and `excluded_geolocations` as the union over every recorded ad group with `geolocations_differ` /
`excluded_geolocations_differ` when they disagree — in the form `update-campaign-targeting` accepts,
plus a `*_editable` flag per member and `not_editable_reasons`. `geo_targets`, `location_facet` and
`targeting` became optional in the schema; a LinkedIn response is byte-identical (pinned by a test).
Read only: one campaign GET and one ad group GET per recorded ad group. Behind
`REDDIT_TARGETING_UPDATE_ENABLED` (400 while off); adopted or unaddressable rows and ad groups gone or
under another campaign are the update's 409. The global_marketing_ops check now runs after the row
loads and only on a non-Reddit row (LinkedIn's, or an unsupported platform's, still 403/503 before the
platform is read): the update applies no ops check to `reddit_targeting`, so neither does its read. Shared guards were extracted from the update
(`redditTargetingRow`, `readRedditTargetingCampaign`, `readRedditAdGroupTargeting`). See
[internal/dispatch](../code/internal-dispatch.md) and [internal/service](../code/internal-service.md).
