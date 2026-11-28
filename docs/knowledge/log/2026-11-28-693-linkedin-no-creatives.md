# 2026-11-28 — #693 LinkedIn monitor: restore the "No ad creatives" item

**Update** — The LinkedIn account monitor raises the legacy BFF's HIGH "No ad creatives — campaign
cannot deliver" action item again, for an ACTIVE campaign holding no creative. It needs only a
creative count per campaign, not the BFF's per-creative metrics breakdown.

- `linkedin.Client.FillCreativeCounts` reads the creatives finder
  (`/adAccounts/{id}/creatives?q=criteria`) for the account's ACTIVE campaigns, 50 per
  `campaigns=List(...)`, at most 20 calls per monitor read, and sets `CreativeCount` from the
  `campaign` each element names. Best-effort: a failed or untrusted listing leaves that chunk nil
  (unknown), which raises nothing and never fails the read.
- `rules.EvaluateLinkedInMonitor` raises the item from a read zero count and, as in the BFF, drops
  the campaign's Underspending item in its favour.
- Behind the new `LINKEDIN_ADS_MONITOR_CREATIVES_ENABLED`, off by default (constants, chart values,
  README, deployment concept). One live monitor read is owed before it is enabled, to confirm the
  finder's elements carry their campaign.
- A campaign row whose list element repeats a key (`"status":"PAUSED","status":"ACTIVE"`, or a
  repeated id) is never counted, budget or not, so it cannot read a false zero. A failed creatives
  read logs a fixed `reason` (`credentials_expired`, `listing_untrusted`, `upstream_status`, ...)
  and the HTTP `status`, never the error text.
- Docs: the account monitor concept's ported-quirks section.

Tests: `internal/platform/linkedin/monitor_creatives_test.go`,
`internal/service/rules/monitor_linkedin_test.go` (`TestLinkedinActionItems_NoCreatives`,
`TestEvaluateLinkedInMonitor_NoCreativesWithoutBudget`),
`internal/dispatch/linkedin_monitor_creatives_test.go`.
