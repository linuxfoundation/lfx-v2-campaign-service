# 2026-12-19 — Google Ads flight-date update (#925)

**Update** — `update-campaign-schedule` (`PATCH …/campaigns/{campaign_id}/schedule`) now serves Google
Ads as well as LinkedIn and Reddit, and takes an optional `start_date` (Google Ads only; 400 on any other
platform). One `campaigns:mutate` moves `end_date_time` (23:59:59 of `end_date` in the ad account's time
zone, as at create) and, with `start_date`, `start_date_time`, only while the campaign has not started.
Refused before any write: past or end-before-start dates (400); REMOVED, ended, a start change on a
started campaign, an unreported status or start, an unknown account time zone (409). Gated by the new
`GOOGLE_ADS_SCHEDULE_UPDATE_ENABLED` (default `"false"`); not probed live. See
[internal/dispatch](../code/internal-dispatch.md) and
[internal/platform/googleads](../code/internal-platform-googleads.md).
