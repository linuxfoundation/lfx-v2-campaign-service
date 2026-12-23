# 2026-12-22 — Performance Max search terms (#1022)

**Update** — `get-campaign-search-terms` now reads a Performance Max campaign from
`campaign_search_term_view`, because `search_term_view` holds no Performance Max data. The
campaign check also reads `campaign.advertising_channel_type` to pick the view. Two new required
response fields: `source` (the view read) and `missing_fields` (row fields the view does not
report: `ad_group_id`, `status`, `added`, `excluded` for Performance Max, empty otherwise).
Those four row fields are now optional and are omitted on Performance Max rows. Search,
Display and Demand Gen send the same query as before. Read-only, no flag. The v26 read is
still to be probed. See
[Google Ads Search Terms Read](../architecture/search-terms-google.md).
