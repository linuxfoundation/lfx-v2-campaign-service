# 2026-12-17 — monitor: "limited by Google" action item is MEDIUM priority (#826)

**Update** — The Google Ads account monitor's "Campaign limited by Google" action item
(`primary_status` `LIMITED`) is now raised at `MED` instead of `HIGH`. Google marks campaigns
LIMITED often and most still serve; `HIGH` stays for items where the campaign cannot deliver.
The budget-only case from #815 is unchanged: the item is still left out when `BUDGET_CONSTRAINED`
is the only reason and the constrained-pacing item fires. See
`architecture/account-monitor-endpoints.md`.
