# 2026-12-10 — A Google campaign removed in Google Ads no longer holds its slot

**Fix** — creating a brief's Google campaign again returned a campaign that had been removed in
Google Ads, reported as this create's success, and nothing new was made (#737). Seen in prod: the
KubeCon EU 2027 Search and Demand Gen probes, removed in Google Ads on 2026-12-09, still held their
slots on 2026-12-10. The reuse check that frees a slot whose upstream object is gone ran only for
platforms without slot versions, and only HubSpot could answer it.

- `GoogleAdsDispatcher.UpstreamGone` answers "gone" only on `GetCampaign`'s clean absence, read
  under the creating customer; missing provenance, another customer or any read error keeps the
  reuse.
- `retireIfGoneUpstream` now runs for any platform whose dispatcher can check. On a versioned slot,
  `nextVersionAfterRetire` claims past every version the slot has used, with
  `ClaimNewCampaignVersion`, so the new campaign's name never repeats the removed one's. A
  concurrent create's replacement (a HIGHER version) found by that read is reused or skipped,
  never duplicated; an OLDER live version is checked upstream in turn, never taken for one.
- A plain create on a versioned slot whose every campaign was deleted claims past the deleted
  versions, not version 1 (Bugbot on #739: a retry after a failed follow-up would otherwise
  recompose the removed campaign's name).
- Other slot-versioned platforms are unchanged: their dispatchers have no checker.

Concepts updated: `code/internal-service.md`, `code/internal-dispatch.md`. Tests:
`internal/service/orchestrator_upstream_gone_test.go`, `internal/dispatch/googleads_upstream_gone_test.go`.
- Review round on #739 (Copilot):
  - The walk over older versions stops after `maxOlderVersionChecks` with a "retry the create" error, never a reuse of a version it did not check.
  - A concurrent replacement that already recorded something upstream reports reconciliation required, not a skip (`replacementInFlight`).
  - A connection failure in the upstream check is logged by its reason token, not its error text (`upstreamCheckErrAttr`).
