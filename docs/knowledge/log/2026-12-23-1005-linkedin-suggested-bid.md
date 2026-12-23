# 2026-12-23 — LinkedIn suggested bid before create (#1005)

**Update** — the audience forecast (`POST /projects/{id}/linkedin-ads/audience-forecast`) takes an
optional `bid_pricing` (`ad_account_id`, `format`, `objective`, `awareness_goal`,
`bidding_strategy`, `daily_budget`, in `linkedInConfig`'s words) and answers `bid_pricing`: the
suggested bid and its range, the bid limits and the daily budget limits LinkedIn's
`GET /rest/adBudgetPricing?q=criteriaV2` returns for the campaign the create would make (LinkedIn
brief LC11, part 2). The bidding is decided by the create's own code (`createBidding`, extracted
from `CreateCampaign`), so the same input is refused with the same sentence, and the criteria are
the forecast's. Gated by `LINKEDIN_ADS_SUGGESTED_BID_ENABLED`, default `"false"` (400 while off),
until one live read passes. See [internal/platform/linkedin](../code/internal-platform-linkedin.md).
