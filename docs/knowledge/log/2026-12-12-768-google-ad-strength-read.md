# 2026-12-12 — Google Ads: Ad Strength read

**Creation** — new read-only route
`GET /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/ad-strength`
(`get-campaign-ad-strength`, #768).

- **What it returns:** Google's Ad Strength, with its own suggestions (`action_items`), for every
  live ad in one Google campaign, plus the rating of each Performance Max asset group.
- **Why:** campaigns are created PAUSED, so operators could not see the rating before enabling
  one, and the ad copy rules ask for EXCELLENT.
- **Guards:**
  - ownership through the brief;
  - provenance and account identity, in the `ReadSettings` order;
  - every row checked against the one campaign.
- **Persistence:** nothing is persisted.

See [ad-strength-google](../architecture/ad-strength-google.md).
