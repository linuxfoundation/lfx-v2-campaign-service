# 2026-12-18 — #857 Reddit conversions on the metrics read

**Update** — the Reddit metrics read can now report `conversions`. For a campaign this service
created with the CONVERSIONS objective, the report also requests `CONVERSION_<EVENT>_CLICKS` for the
`conversionEvent` the create recorded on the campaign's result (`PURCHASE` when none was given;
campaigns created before this record none and keep conversions unavailable) and reports the integer sum as
`conversions` (`conversions_status` `reported`; an empty report is a measured zero; a row without the
value or with `null` leaves it `unavailable`). Behind `REDDIT_CONVERSIONS_METRICS_ENABLED` (chart
default `"false"`), which needs `REDDIT_METRICS_ENABLED` too: off, the read is unchanged.

**Why** — Reddit conversions were missing from the per-campaign Reddit metrics read (queue D16; the account monitor still reads none).
The field comes from Reddit's public OpenAPI report field enum and has not been read against a live
account, so the flag stays off until one read confirms it.
