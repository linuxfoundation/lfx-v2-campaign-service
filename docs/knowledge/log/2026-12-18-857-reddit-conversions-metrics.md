# 2026-12-18 — #857 Reddit conversions on the metrics read

**Update** — the Reddit metrics read can now report `conversions`. For a campaign this service
created with the CONVERSIONS objective, the report also requests `CONVERSION_<EVENT>_CLICKS` for the
recorded `conversionEvent` (`PURCHASE` when none was recorded) and reports the integer sum as
`conversions` (`conversions_status` `reported`; an empty report is a measured zero; a row without the
value or with `null` leaves it `unavailable`). Behind `REDDIT_CONVERSIONS_METRICS_ENABLED` (chart
default `"false"`), which needs `REDDIT_METRICS_ENABLED` too: off, the read is unchanged.

**Why** — Reddit conversions were the one metrics gap left on the Reddit monitor view (queue D16).
The field comes from Reddit's public OpenAPI report field enum and has not been read against a live
account, so the flag stays off until one read confirms it.
