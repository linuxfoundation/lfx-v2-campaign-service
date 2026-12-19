# 2026-12-20 — Reddit entity list: bounded planning and missing ids (#911)

**Fix** — `list-reddit-campaign-entities` planned every recorded entity before applying its
24-entity cap, re-decoding the row's Result for each ad; it now decodes the row once and stops
planning one entry past the cap (order, `truncated` and the legacy `adGroupId` / `adId` fallback
unchanged). A Reddit response naming no `ad_account_id` was a `conflict`; it is now `unknown`, as
its lever answers it with a 503, not a 409, and records the call as an error. A missing
`campaign_id`, or an ad's missing `ad_group_id`, stays `conflict`, because the lever refuses it with
the same 409 as a differing one, but with its own reason instead of "another campaign / ad group".
The `reddit-campaign-entity` schema now has an explicit example, so generated samples no longer pair
`read_state: read` with a `reason`.
