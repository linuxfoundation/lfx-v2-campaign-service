# 2026-12-23 — Google Ads recommendations read (#1098)

**Creation** — `get-campaign-recommendations` (`GET .../briefs/{brief_id}/campaigns/{campaign_id}/recommendations`)
reads one Google Ads campaign's optimization score and weight and Google's recommendations for it:
resource name, type, dismissed flag and the base and potential impact estimates, every figure Google
did not give left absent. Any campaign type. Read-only, no flag, under the existing `briefs/**`
rule. Google brief item C30 part 1; applying and dismissing is part 2. See
[Google Ads Recommendations Read](../architecture/recommendations-google.md).
