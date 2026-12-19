# 2026-12-19 — #902 Reddit spend cap and per-ad-group budgets

**Update** — `redditConfig.adGroupBudgets` turns campaign budget optimization off for a Reddit
create: the campaign carries `is_campaign_budget_optimization: false` and no budget or campaign
bidding, and each ad group its own `goal_type` and `goal_value` (micro-units). Keys are
`communities` and `keywords` for a create with subreddits and keywords (the two split ad groups
of #804), else `adGroup`; `budgetUsd` must equal their total, and each ad group must clear Reddit's
$5 daily minimum on its own. Refused beside `attributionWindow`, `schedule` or a
`targetCost`/`costCap` bidding, which Reddit documents only under CBO. The budget lever keeps
answering 409 for a CBO-off campaign. `redditConfig.spendCap` is sent as the campaign's
`spend_cap` in micro-units; that field name is unverified. Each is behind its own flag,
`REDDIT_ADGROUP_BUDGETS_ENABLED` and `REDDIT_SPEND_CAP_ENABLED` (chart default `"false"`), and a
breach or a field sent while its flag is off is the synchronous 400 from `PreflightCreate`,
re-checked at dispatch before any Reddit call. Not role-gated. Both stay off until a paused live
create confirms the shapes.
