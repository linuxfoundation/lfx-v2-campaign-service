# 2026-12-19 — Google Ads search terms read (#935)

**Creation** — `get-campaign-search-terms` (`GET .../briefs/{brief_id}/campaigns/{campaign_id}/search-terms?days=`)
reads one Google Ads campaign's search terms with one `search_term_view` GAQL query, after the Ad
Strength read's campaign check, over the account monitor's trailing-days window. Each term carries
its ad group, Google's targeting status with derived `added` / `excluded` flags, impressions,
clicks, cost (micros, in `currency`) and conversions; at most 200 by impressions, with `truncated`.
Read-only, no flag, under the existing `briefs/**` rule; provenance and account guards are the Ad
Strength read's. Google row G21. See
[Google Ads Search Terms Read](../architecture/search-terms-google.md).
