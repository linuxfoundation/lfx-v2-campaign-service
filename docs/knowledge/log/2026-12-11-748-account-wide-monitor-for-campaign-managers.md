# 2026-12-11 — #748 Account-wide monitor read admitted for every campaign manager

**Update** — The account monitors' `scope=account` read (#672) no longer requires
`global_marketing_ops`. `ConnectionService.admitAccountWideMonitor` now checks only the deployment
flag and the scope value. The two account-scope `openfga_check` entries are gone from the
project-api gateway rule, so `campaign_manager` admits the read. The Goa design drops the
monitors' 403. The ConnectionService no longer takes a marketing-ops checker: the account-wide
read was its only use.

Why: on 11 Dec 2026 Shiv and Misha decided that self-serve's Monitor and Optimize tabs get an
ad-account picker on every platform and show every enabled campaign on the picked account,
however it was created, to everyone with campaign access. Foundations and ad accounts do not map
one-to-one. This knowingly widens lfx-self-serve-ops#897's project scoping.
`ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED` stays off by default and remains the switch.
