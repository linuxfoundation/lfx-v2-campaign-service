# 2026-12-11 — #744 Google monitor returns recorded campaigns that have not served

**Fix** — The project-scoped Google Ads account monitor dropped every recorded campaign with no
impressions in the window, because it read the whole customer with `metrics.impressions > 0` and
then kept the project's ids. Every campaign this service creates starts PAUSED, so a new
campaign was missing from its project's Monitor and Optimize tabs until it served. In prod, on
11 Dec, CNCF's three recorded campaigns on LF Core (PAUSED, no impressions) produced an empty
monitor.

`GoogleAdsDispatcher` now implements `service.ScopedAccountMonitorReader`
(`ReadAccountMonitorIn`) through the new `googleads.Client.ListAccountCampaignsIn`. That method
runs the metrics query for `campaign.id IN (...)` and an attribute-only query for the same ids,
and appends any campaign with no metrics as a zero-metric row. The account-wide and unscoped read
(`ListAccountCampaigns`) is unchanged. The rule engine already reads such a row as one MED
"Campaign is paused" item, with no pacing item. An ENABLED campaign with a budget that has not
served now appears too, and gets the MED underspending item, which is deliberate: a live campaign
that is not delivering is something the operator should see.
