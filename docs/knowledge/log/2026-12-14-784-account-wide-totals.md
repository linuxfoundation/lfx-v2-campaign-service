# 2026-12-14 — monitor: account-wide totals cover the whole account (#784)

**Fix** — The account-wide monitor (`scope=account`) listed only the campaigns enabled now
(#751) and summed its totals from that list, so spend from campaigns that served in the window but
have since paused or completed disappeared from the KPI strip (prod: LinkedIn LF Events, 30 days,
$0 against Campaign Manager's $969.81 from two COMPLETED ad sets). Per Misha's 14 Dec decision the
list stays enabled-only and the totals now cover the account's whole delivery: each dispatcher
reports `model.AccountDeliveryTotals` read before any status filter (LinkedIn's whole analytics
pivot, Meta's whole Insights read, a Google Ads `FROM customer` query, one unfiltered Reddit
report, the finished report on Microsoft Ads and X), `Orchestrator.filterAccountWideRead` keeps it
on the account-wide read only and logs rows listed, per status and kept with the totals source,
and `buildAccountMonitor` uses it for spend, impressions, clicks, conversions and
`unmeasured_campaigns`. Google's and Reddit's extra call is the optional
`service.AccountDeliveryTotalsReader`, made only on the account-wide read and best-effort; an
account figure below the listed rows' own sum is distrusted in favour of that sum, and Google's
`customer.currency_code` labels the totals when no campaign is listed. Copilot's review on #788:
that extra call reads the window the campaign read reported (`AccountMonitorRead.Window`, resolved
once), so the two cannot cover different days across UTC midnight; and `unmeasured_campaigns`
never under-reports when the listed sum replaces a distrusted or failed account figure (at least
the figure's count, and at least 1). Also on #788: LinkedIn reads the ad account's own currency
(`GET /adAccounts/{id}`) only when no campaign is listed, and the triage log line leaves the
account id out like every other monitor log. A failed currency read's error, which the
orchestrator logs, names the path as the literal `adAccounts/{id}` and never the account. The project-scoped read, the rule engine and action
items are unchanged.
See [Account-Monitor Endpoints](../architecture/account-monitor-endpoints.md).
