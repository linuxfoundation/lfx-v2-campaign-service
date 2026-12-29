# 2026-12-29 — #881, #1176 Reddit manual bids and the spend cap need the right budget

**Fix** — two Reddit create choices are now refused with a 400 before any job, and again at dispatch,
when they come with a budget Reddit does not take them with:

- **Manual bids (#881).** A paused prod create on campaign-service 1.0.79 sent a manual CPC bid with
  campaign budget optimization (CBO) on, and Reddit refused the campaign request with a 400 that named
  no field. Its spec lists `MANUAL_BIDDING` as an ad-group strategy only. A manual bid on any objective
  now needs `redditConfig.adGroupBudgets`, which turns CBO off and puts the bid on the ad groups.
- **Spend cap (#1176).** The spec takes `spend_cap` under CBO only with a daily budget. `spendCap` now
  needs `budgetType` `"daily"` or `adGroupBudgets`. No live create has sent one; this rule comes from
  the spec alone.

No new flags, but manual CPC on traffic, which had no flag, now needs `REDDIT_ADGROUP_BUDGETS_ENABLED`
because it needs `adGroupBudgets`. Automatic, target cost and cost cap creates send exactly what they did before. Each
option still needs one paused live create after the release.
