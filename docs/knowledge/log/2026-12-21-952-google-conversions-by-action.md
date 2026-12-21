# 2026-12-21 — Google Ads conversions by action read (#952)

**Creation** — `get-campaign-conversions-by-action` (`GET .../briefs/{brief_id}/campaigns/{campaign_id}/conversions-by-action?days=`)
reads one Google Ads campaign's conversions per conversion action (id, name, conversions, all
conversions, conversion value) with one `campaign` GAQL query segmented by
`segments.conversion_action`, plus its campaign-level view-through conversions from one
unsegmented query, after the live-campaign check now shared with the search terms read
(`checkLiveCampaign`). At most 100 actions, with `truncated`. Read-only, no flag, under the
existing `briefs/**` rule; provenance and account guards are the search terms read's. Google row
G20. See [Google Ads Conversions by Action Read](../architecture/conversions-by-action-google.md).
