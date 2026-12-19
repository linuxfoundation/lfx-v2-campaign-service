# 2026-12-18 — monitor: action item for a Google campaign with a disapproved ad (#847)

**Update** — The Google Ads account monitor raises a `HIGH` action item for a campaign whose
`primary_status_reasons` include `HAS_ADS_DISAPPROVED`: open the campaign's ads, read the policy
reason, then fix and resubmit or appeal. It is left out when the campaign's `primary_status` is
`PAUSED`, `REMOVED` or `ENDED`, and fetch-failed rows never reach the rules. When disapproval is
the only reason, the item replaces the "Campaign limited by Google" item, and that item's advice
never offers the bid or match-type fix for it. Severity, wording and filter match the BFF rule
lfx-self-serve#7406 added. During rollout the BFF copy should first add its item only when this
service's response has none for that campaign, then be removed once a version without this rule
is no longer a rollback target. See `architecture/account-monitor-endpoints.md`.
