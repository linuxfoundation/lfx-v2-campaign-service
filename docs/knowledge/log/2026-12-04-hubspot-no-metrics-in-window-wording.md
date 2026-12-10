# 2026-12-04 — HubSpot gets its own "no data in the window" sentence

**Update** — `domain.ErrNoMetricsInWindow` was rendered with one generic sentence on both the
campaign-scoped 409 (`GetCampaignMetrics`) and the aggregate `not_ready` row
(`classifyBriefMetricsErr`): "the platform reported no data for this campaign in the requested
window — it may not have run inside the window, may not have been sent or started yet, or may
no longer exist upstream". On the email channel that is the ordinary state of a staged draft
nobody has sent, and operators read the sentence as an error on every unsent draft (product
feedback, 2026-12-03).

- `noMetricsInWindowReason(platform)` (`internal/service/brief.go`) now answers both sites, so
  they cannot drift. For `hubspot` it says: "HubSpot has no send statistics for this email yet.
  It is still an unsent draft, was sent outside the selected window, or was deleted in HubSpot."
  Every other platform keeps the generic sentence. The 409 status, the `not_ready` row status
  and the sentinel itself are unchanged.
- Tests: `brief_metrics_test.go` (sentinel table: HubSpot, plus a Google Ads row pinning the
  generic sentence) and `brief_test.go` (`TestGetCampaignMetrics_NoDataInWindowIs409NotAnOutage`).

Concept: [internal/service](../code/internal-service.md) § "Brief-wide metrics read".
