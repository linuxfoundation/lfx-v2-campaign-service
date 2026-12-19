# 2026-12-19 — Reddit: pause or resume one ad group or one ad (#900)

**Update** — Two new levers pause or resume ONE ad group or ONE ad of a live Reddit campaign:
`toggle-reddit-ad-group-status` (`POST …/campaigns/{id}/reddit-ad-groups/{ad_group_id}/status`) and
`toggle-reddit-ad-status` (`POST …/campaigns/{id}/reddit-ads/{ad_id}/status`). Only the ad groups and
ads the create recorded are accepted. Each reads the entity first (`GET /ad_groups/{id}` or
`/ads/{id}`, the cs#800 top-level form; account, campaign and, for an ad, ad group checked) and sends
one `configured_status` PATCH. A deliberate pause is recorded on the campaign row
(`userPausedAdGroupIds` / `userPausedAdIds`) under the Meta levers' record rules, and
`toggle-campaign-status` ACTIVE now leaves those entities PAUSED after reading Reddit to prove it
(ACTIVE there is 409, unreadable 503, nothing written). Gated by the new
`REDDIT_ENTITY_STATUS_ENABLED` (default `"false"`). There is no Reddit ad-group or ad list read, so
`deliberately_paused` is reported on the levers' 200 only. For Reddit Optimize controls in
lfx-self-serve.
