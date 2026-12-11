# 2026-12-11 — #751 Account-wide monitor read returns enabled campaigns only

**Update** — The account-wide monitor read (`scope=account`) now returns every campaign ENABLED
now on the picked ad account, whether or not it served in the window, and no paused one. This
follows the product decision of 11 Dec 2026 (Shiv with Misha): Monitor and Optimize show every
enabled campaign on the account the operator picks, whoever created it.

- Google Ads: `googleads.Client.ListAccountCampaigns` replaced `metrics.impressions > 0` and the
  ENABLED/PAUSED status filter with `campaign.status = 'ENABLED'` and
  `campaign.serving_status != 'ENDED'` (a campaign past its end date stays ENABLED), and adds an attribute-only
  query (no `segments.date`) for enabled campaigns with no metrics in the window, as
  `ListAccountCampaignsIn` does for the scoped read (#744).
- Every platform: `Orchestrator.keepEnabledAccountWideRows` keeps only rows in the platform's
  enabled status (`ENABLED` on Google Ads, `ACTIVE` on LinkedIn, Meta, Reddit and X, `Active` on
  Microsoft), on both the live and the report-backed account-wide reads. It replaces Meta's
  `dropUndeliveredPausedMetaRows` (#707).
- Microsoft gains `scope=account` (it had no `scope` before), admitted exactly as on the other
  platforms behind `ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED`, with a provenance classifier
  (`MicrosoftDispatcher.MonitorProvenanceOf`) so a same-id record from another account never
  labels a row. Without `scope` its read is unchanged.

The project-scoped read is unchanged and still lists the project's own paused campaigns.
