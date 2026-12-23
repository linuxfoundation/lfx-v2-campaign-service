# 2026-12-23 — Meta end-date update (#979)

**Update** — `update-campaign-schedule` (`PATCH …/campaigns/{campaign_id}/schedule`) now serves Meta as well
as LinkedIn, Reddit and Google Ads. `end_time` (23:59:59 UTC of `end_date`, as the create sends it) is moved
on the ad set the create recorded, because the create puts the flight there and not on the campaign.
Refused before any write: past or not after the start (400); adopted (no recorded ad set), the ad set gone
or not under the campaign, campaign or ad set deleted/archived, ended, or a status or start Meta does not report (409). Meta's
minimum budget for the longer flight varies by account, so Meta's definite refusal is reported as a 400. Only
a 2xx with `success: true` is applied; an unconfirmed write is a 503. Gated by the new `META_SCHEDULE_UPDATE_ENABLED` (default `"false"`); not probed
live. See [internal/dispatch](../code/internal-dispatch.md) and
[internal/platform/meta](../code/internal-platform-meta.md).
