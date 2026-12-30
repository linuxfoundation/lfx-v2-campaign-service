# 2026-12-29 — Meta campaign budget (#1205)

**Creation** — `metaConfig.campaignBudget` puts the budget and bid strategy on the Meta campaign instead of its ad sets,
behind `META_CAMPAIGN_BUDGET_ENABLED` (off by default). `adSets` entries then carry no budget. `spendCap`,
`adSchedule` and `frequencyCap` are refused beside it. The budget change and the settings readback of such a campaign use
the campaign's budget. Not verified against a live ad account. See
[internal/platform/meta](../code/internal-platform-meta.md).
