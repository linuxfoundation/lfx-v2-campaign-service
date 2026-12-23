---
type: "Architecture Doc"
title: "Google Ads Placements Read"
description: "The Google Ads placements read (#1028, C21): where one Display, Demand Gen or Performance Max campaign's ads were shown, from detail_placement_view per ad group with impressions, clicks, cost and conversions, or from performance_max_placement_view with impressions only and the other fields named missing, over the account monitor's trailing-days window, read live and never persisted."
resource: "internal/service/brief_placements.go"
---

# Google Ads Placements Read

`GET /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/placements?days=30`
(`get-campaign-placements`, `campaign_manager` through the RuleSet's `briefs/**`, #1028, gap G22).
Design in `design/placements.go`; service in `internal/service/brief_placements.go`; dispatcher in
`internal/dispatch/googleads_placements.go`; client in `internal/platform/googleads/placements.go`.

## The request

Two read-only GAQL searches under the customer the campaign recorded:

1. The live-campaign check with the channel type (`readLiveCampaign`, shared with the search terms
   and results by channel reads). No row is 404. A type other than `DISPLAY`, `DEMAND_GEN` or
   `PERFORMANCE_MAX` is 400 (`ErrPlacementsUnsupported`), never an empty list.
2. Display and Demand Gen: `SELECT campaign.id, ad_group.id, customer.currency_code,
   detail_placement_view.placement, .display_name, .placement_type, .target_url,
   metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions FROM
   detail_placement_view WHERE segments.date BETWEEN '<start>' AND '<end>' AND campaign.id IN
   (<id>) ORDER BY metrics.impressions DESC LIMIT 201`.
   Performance Max: the same shape on `performance_max_placement_view` with `metrics.impressions`
   only and no ad group or currency.

- **Missing, never zero:** at v26 `performance_max_placement_view` has one metric,
  `metrics.impressions`, and no ad group. PMax rows omit `ad_group_id`, `clicks`, `cost_micros` and
  `conversions`, the envelope's `missing_fields` names them, and `currency` is absent.
- **Window:** the account monitor's trailing `days` UTC days, 7..90, default 30.
- **Cap:** 200 rows by impressions, `truncated` when there were more. Ties are ordered by placement
  then ad group.
- **placement_type** is Google's `PlacementType` as sent (open set); absent is `UNSPECIFIED`.

## Trust rules

The answer is refused (503) rather than reported in part when any row names another campaign, has
invalid UTF-8, an unpaired surrogate or a repeated key, has no placement or (Display, DG) no
canonical ad group id, repeats a placement in one ad group (or in the campaign on the PMax view),
or has an unreadable or negative metric.

## Guards

Provenance and account checks are the search terms read's. Any platform but Google Ads is 400
before the orchestrator. No feature flag: nothing but the reads is sent to Google. The live read on
v26, and whether Demand Gen campaigns report through `detail_placement_view`, are still to be
probed (see #1028).
