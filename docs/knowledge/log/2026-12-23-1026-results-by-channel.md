# 2026-12-23 — Google Ads results by channel read (#1026)

**Creation** — `get-campaign-results-by-channel` (`GET .../briefs/{brief_id}/campaigns/{campaign_id}/results-by-channel?days=`)
reads one Performance Max or Demand Gen campaign's impressions, clicks, cost and conversions per
Google network (`segments.ad_network_type`), each with a readable label; an unknown network passes
through. Another campaign type is 400. Read-only, no flag, under the existing `briefs/**` rule.
Google brief item C12b. See
[Google Ads Results by Channel Read](../architecture/results-by-channel-google.md).
