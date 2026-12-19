# 2026-12-19 — Reddit end-date update (#903)

**Update** — `update-campaign-schedule` (`PATCH …/campaigns/{campaign_id}/schedule`) now serves Reddit
as well as LinkedIn. `end_time` (00:00 UTC of `end_date`, as the create sends it) is PATCHed on the
campaign and on every ad group the create recorded — both groups of a split create — with the
campaign first for a later end and the ad groups first for an earlier one. Refused before any write:
past, not after the start, a lifetime budget the longer flight puts under Reddit's $5 a day (400);
adopted (no recorded ad group), archived/deleted, ended, CBO off, an ad group gone or not under the
campaign (409). A failure after one write applied is a 503 "partially applied". Gated by the new
`REDDIT_SCHEDULE_UPDATE_ENABLED` (default `"false"`); not probed live. The Reddit targeting update
is not in this change. See [internal/dispatch](../code/internal-dispatch.md) and
[internal/platform/reddit](../code/internal-platform-reddit.md).
