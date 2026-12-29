# 2026-12-29 — Reddit account-wide monitor reports only on active campaigns (#1178)

**Fix** — the account-wide Reddit monitor sent a report for every ACTIVE and PAUSED campaign, then
dropped the paused rows. In prod those reports used up the ledger's 45 slots a minute: 5 of 5 active
campaigns came back `throttle`, the account totals report was refused too, and the page showed $0.
The logs counted 24 to 56 `budget_refused` per read and no Reddit 429.

The orchestrator now uses `service.EnabledAccountMonitorReader` on that read (Reddit:
`ReadEnabledAccountMonitor` → `reddit.Client.ListActiveAccountCampaignsInWindow`). The
project-scoped read still reports on the project's own paused campaigns. If the account totals
report fails, the `listed_rows` fallback now covers active campaigns only, and still counts at least
one unmeasured campaign. Not yet checked against the live account.
See [internal/platform/reddit](../code/internal-platform-reddit.md).
