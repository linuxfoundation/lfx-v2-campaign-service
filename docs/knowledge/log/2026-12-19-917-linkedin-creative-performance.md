# 2026-12-19 — LinkedIn per-creative performance read (#917)

**Creation** — `get-campaign-creative-performance` (`GET .../briefs/{brief_id}/campaigns/{campaign_id}/creative-performance?days=`)
reads one LinkedIn campaign's delivery per creative with one Ad Analytics pivot=CREATIVE request,
filtered by the campaign and its recorded ad account, over the account monitor's trailing-days
window. It projects the monitor's field set (now the constant `monitorAnalyticsFields`, shared
with the pivot=CAMPAIGN read through `decodeAnalyticsPivotRows`) and names the ad account's
currency. Read-only, no flag, under the existing `briefs/**` rule. LinkedIn row L16; the legacy
BFF's per-campaign pivot=CREATIVE read was not ported (#693) and this replaces it on demand. See
[LinkedIn Creative Performance](../architecture/linkedin-creative-performance.md).
