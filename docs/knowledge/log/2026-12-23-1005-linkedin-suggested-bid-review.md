# 2026-12-23 — Suggested bid: account role, system scope, lead gen formats (#1005)

**Fix** — PR review of cs#1012 (lfx-one, Copilot). While account selection is on,
`bid_pricing.ad_account_id` now needs `global_marketing_ops`, as the create's `adAccountId` does,
so a `campaign_manager` cannot price on another foundation's granted account. The LF system row
with no account keeps its system provenance (`systemScoped`). A lead generation price refuses
carousel, boost and text, as `ValidateLeadGen` does (`leadGenFormatError`, shared). An answer
must carry exactly one element and known ISO-4217 currencies, and the published `bid_pricing`
example is a request the create accepts. After merging main, `createBidding` carries the video
views plan (#1000) too, and `bid_pricing.objective` accepts `video_views`, priced as the video
create it names. See
[internal/service](../code/internal-service.md).
