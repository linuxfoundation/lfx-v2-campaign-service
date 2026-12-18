# 2026-12-18 — #878 Reddit audience read: daily trend (date dimension)

**Update** — `get-reddit-ads-audience` accepts `date` in its `dimensions` list: Reddit's DATE
report breakdown, requested as `[CAMPAIGN_ID, DATE]` with `DATE` echoed in `fields`: one bucket
per UTC day of the window that Reddit reported delivery for, summed across the project's campaigns,
oldest first; days with no rows are absent, not zero (the Self Serve chart fills the window). Each row's day is read from the report `Metric` property `date` (`["string","null"]`,
`format: date`, example `2021-01-01` in Reddit's published Ads API v3 document) and must be a real
calendar date written exactly `YYYY-MM-DD` inside the window's UTC days, first and last inclusive;
a missing, `null`, unreadable or out-of-window day fails the read closed (503, fixed text, no
partial buckets). The day is returned as the bucket's `value` and in a new `date` field
(`format: date`), absent on every other dimension. Behind its own default-off flag,
`REDDIT_AUDIENCE_DATE_DIMENSION_ENABLED` (exact `"true"`, chart default `"false"`), independent of
`REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED`; asked for while it is off, the read is the "not
supported" 400, before the scope lookup. The bad-list 400 now names `date` among the dimensions a
deployment may enable. `date` counts toward the 3-dimension cap, so the 24-report plan is
unchanged, and the report guard key's ordered dimension list keeps `date,gender` and
`gender,date` apart. See [Reddit Audience Insights](../architecture/audience-insights-reddit.md).
