# 2026-12-23 — LinkedIn: choose an existing campaign group (#1066)

**Update** — a LinkedIn create may name `linkedInConfig.campaignGroupId`, an existing campaign group
of the ad account, instead of the event's own group, and `GET
/projects/{project_id}/linkedin-ads/campaign-groups` lists the account's ACTIVE, PAUSED and DRAFT
groups. Both are behind `LINKEDIN_ADS_CAMPAIGN_GROUP_SELECTION_ENABLED` (chart default `"false"`).
The group is checked before anything is created and its end goes through
`ensureCampaignGroupCoversEnd`. LC10, part 1. See
[internal/platform/linkedin](../code/internal-platform-linkedin.md).
