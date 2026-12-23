# 2026-12-23 — Google Search creates send no language criteria (#977)

**Fix** — Google ends manual language targeting on Search campaigns in January 2027 and refuses
`CampaignCriterion.language` there with `OPERATION_NOT_PERMITTED_FOR_CONTEXT`. campaign-service
sent the languages in the same `campaignCriteria:mutate` as the ad schedules, devices and
demographic exclusions, before the ad group, so the refusal would have left a paused campaign
with no ad groups, keywords or ads. On Search, `googleAdsConfig.languages` is now validated, not
sent, and reported in the create's steps (`campaign_criteria.go`, `campaign.go`). Dropped rather
than refused because self-serve sends EN by default. The other channels are unchanged.
