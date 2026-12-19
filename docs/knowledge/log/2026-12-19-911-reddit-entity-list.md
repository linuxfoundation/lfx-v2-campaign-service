# 2026-12-19 — Reddit: list a campaign's recorded ad groups and ads (#911)

**Update** — New read `list-reddit-campaign-entities` (`GET …/campaigns/{id}/reddit-entities`)
lists the ad groups and ads the create recorded on a Reddit campaign row — exactly the entities
`toggle-reddit-ad-group-status` and `toggle-reddit-ad-status` (#900) accept — so the self-serve
Optimize screen can show those levers. Each entry has `id`, `kind`, Reddit's `name`,
`parent_ad_group_id`, the recorded `targeting`, a `read_state` (`read` / `unknown` / `conflict`),
the live `configured_status` (top-level `GET /ad_groups/{id}` or `/ads/{id}` with the levers'
account, campaign and ad-group checks) and `deliberately_paused` from the row. One entity never
fails the read: an unreadable one is `unknown`, one reported elsewhere is `conflict` with nothing
Reddit reported. An adopted campaign gets an empty list and a `reason`. At most 24 entities are read
(`truncated`). The `ETag` header is the row version, the If-Match for the levers. Gated by the
levers' `REDDIT_ENTITY_STATUS_ENABLED`; nothing is written. `EntityStatus` gained `Name`.
