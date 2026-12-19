# 2026-12-19 — #890 Reddit audience read: results by ad group and by ad

**Update** — `get-reddit-ads-audience` accepts `ad_group` and `ad` in its `dimensions` list:
Reddit's `AD_GROUP_ID` and `AD_ID` report breakdowns, requested as `[CAMPAIGN_ID, AD_GROUP_ID]` or
`[CAMPAIGN_ID, AD_ID]` with the breakdown echoed in `fields`, one bucket per ad group or ad, summed
across the project's campaigns and ordered by impressions. The rows carry the `Metric` properties
`ad_group_id` (string) and `ad_id` (string, `^[0-9]+$`) in Reddit's published Ads API v3 document;
the id is returned verbatim as the bucket `value` and must be letters, digits and underscores, led by
a letter or digit, at most 64 bytes. A missing, `null` or out-of-charset id fails the read closed (503, fixed text, no
partial buckets). This is the measurement the split ad groups of #807 were made for (D18). Behind
its own default-off flag, `REDDIT_AUDIENCE_AD_DIMENSIONS_ENABLED` (exact `"true"`, chart default
`"false"`), independent of the extra and date flags; asked for while it is off, the read is the "not
supported" 400, before the scope lookup. The bad-list 400 now names `ad` and `ad_group` among the
dimensions a deployment may enable. Both count toward the 3-dimension cap, so the 24-report plan is
unchanged. See [Reddit Audience Insights](../architecture/audience-insights-reddit.md).
