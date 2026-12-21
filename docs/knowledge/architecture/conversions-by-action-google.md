---
type: "Architecture Doc"
title: "Google Ads Conversions by Action Read"
description: "The Google Ads conversions by conversion action read (#952, row G20) behind the Optimize conversions-by-action table: one campaign query segmented by conversion action plus one unsegmented view-through query for one campaign over the account monitor's trailing-days window, read live and never persisted."
resource: "internal/service/brief_conversions_by_action.go"
---

# Google Ads Conversions by Action Read

`GET /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/conversions-by-action?days=30`
(`get-campaign-conversions-by-action`, `campaign_manager` through the RuleSet's `briefs/**`, #952,
Google row G20). Design in `design/conversions_by_action.go` (declared by
`conversionsByActionMethod()`, called from the briefs service in `design/brief.go`); service in
`internal/service/brief_conversions_by_action.go` (`ConversionsByActionReader`,
`Orchestrator.ReadCampaignConversionsByAction`, `BriefService.GetCampaignConversionsByAction`);
dispatcher in `internal/dispatch/googleads_conversions_by_action.go`; client in
`internal/platform/googleads/conversions_by_action.go`.

## The request

Three read-only GAQL searches under the customer the campaign recorded:

1. The live-campaign check shared with the search terms read (`checkLiveCampaign`): no ENABLED
   or PAUSED campaign is `ErrPlatformCampaignAbsent` (404).
2. `SELECT campaign.id, customer.currency_code,
   customer.conversion_tracking_setting.google_ads_conversion_customer, segments.conversion_action,
   segments.conversion_action_name, metrics.conversions, metrics.all_conversions,
   metrics.conversions_value FROM campaign WHERE segments.date BETWEEN '<start>' AND '<end>' AND
   campaign.id IN (<id>) ORDER BY metrics.conversions DESC, metrics.all_conversions DESC LIMIT 101`.
3. `SELECT campaign.id, metrics.view_through_conversions FROM campaign WHERE segments.date BETWEEN
   '<start>' AND '<end>' AND campaign.id IN (<id>)`: Google cannot select view-through
   conversions with `segments.conversion_action`, so they are one campaign-level figure.

- **Window:** the account monitor's: the trailing `days` UTC days ending today, `days` 7..90,
  default 30.
- **Aggregation:** `segments.date` is filtered but not selected, so query 2 returns one row per
  conversion action for the whole window and query 3 at most one row.
- **Cap:** 100 actions with one probe row; `truncated` reports more. All returned rows, the probe
  included, are ordered by conversions, all conversions (both descending) and id, and then the
  first 100 are kept. Which actions tied on both metrics fall inside Google's LIMIT stays Google's
  choice, as the query orders only by metrics.
- **Currency:** `customer.currency_code` from the action rows, absent when any row disagrees or
  there are none.

## Trust rules

The answer is refused (503) rather than reported in part when any row, the probe included, names
another campaign (`assertCampaignInScope`), fails `decodeGuardedRow`, names no
`customers/<owner>/conversionActions/<canonical id>` whose owner is this customer or the
customer the row names as its conversion-tracking owner (cross-account conversion tracking makes
that a manager), repeats an action id, has a NaN,
infinite or negative conversion figure, or when the view-through query returns more than one row or
an unreadable or negative count.

## Guards

Provenance and error mapping are the search terms read's: a row that does not record its creating
customer is 409 (re-dispatch) before the connection is resolved, a connection that resolves to
another customer is 409, both before Google is searched, and any platform but Google Ads is 400
before the orchestrator. No feature flag: nothing but the reads is sent to Google.
