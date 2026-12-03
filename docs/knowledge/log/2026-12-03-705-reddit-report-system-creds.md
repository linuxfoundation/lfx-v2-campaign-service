# 2026-12-03 — Reddit audience and keyword reads resolve the LF system account (#705)

**Fix** — the Reddit audience and keyword reads resolved their credential through `resolveOwned`
(the project's own connection only), so a project whose Reddit campaigns were created on the LF
system account got a 404 "no reddit-ads connection" from both, while its Monitor tab read the same
campaigns through the system account (#615). Seen after the #2217 prod probe on 3 Dec 2026.

`redditReportClient` now resolves with `credsSource.monitorResolver`, keyed on the one account every
campaign in scope records it was created under (`redditScopeRecordedAccount`): the project's own
connection when it is configured for that account, otherwise the LF system row when THAT is. The
system credential reads only its own account; any other is a 404 before a client is built. A scope
that does not record one account keeps `resolveOwned` and is refused by `redditScopeForAccount` as
before. The trust boundary is the monitor's and LinkedIn's audience read's (#581): the scope is this
service's own rows for the project, every entry must be recorded under the resolved account, and
every report is filtered to those campaign ids.

Tests: `reddit_report_creds_test.go` (both reads, six credential cases, plus the helper's table);
the two "only the LF system connection" refusal rows now put the system row on another account.
