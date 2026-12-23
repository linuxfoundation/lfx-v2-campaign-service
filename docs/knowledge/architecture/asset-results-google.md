---
type: "Architecture Doc"
title: "Google Ads Results per Asset Read"
description: "The Google Ads results per asset read (#1034, C22): one Search, Demand Gen or Performance Max campaign's impressions, clicks, cost and conversions per asset and slot, from ad_group_ad_asset_view per ad with Google's performance label, pin and enabled flag, or from asset_group_asset per asset group with its status and the fields that view lacks named missing, over the account monitor's trailing-days window, read live and never persisted."
resource: "internal/service/brief_asset_results.go"
---

# Google Ads Results per Asset Read

`GET /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/asset-results?days=30`
(`get-campaign-asset-results`, `campaign_manager` through the RuleSet's `briefs/**`, #1034, gap G23).
Design in `design/asset_results.go`; service in `internal/service/brief_asset_results.go`; dispatcher
in `internal/dispatch/googleads_asset_results.go`; client in
`internal/platform/googleads/asset_results.go`. Ad Strength (per ad and per asset group) stays
`get-campaign-ad-strength`'s and is not repeated here.

## The request

Two read-only GAQL searches under the customer the campaign recorded:

1. The live-campaign check with the channel type (`readLiveCampaign`). No row is 404. `DISPLAY`
   is 400 (`ErrAssetResultsDisplay`): the v26 reference says `ad_group_ad_asset_view` "does not
   support Responsive Display Ads". Any type but `SEARCH`, `DEMAND_GEN` and `PERFORMANCE_MAX` is
   400 too, never an empty list.
2. Search and Demand Gen: `ad_group_ad_asset_view` with `ad_group.id`, `ad_group_ad.ad.id`, the
   asset's id, type, name, text, image URL and YouTube id, the view's `field_type`,
   `performance_label`, `pinned_field` and `enabled`, and impressions, clicks, cost and conversions.
   Performance Max: `asset_group_asset` with `asset_group.id`, the same asset fields, `field_type`
   and `status` and the same four metrics. Neither view is filtered on status: an asset removed in the
   window still had that window's delivery, and its PMax `status` says so. Both
   filter `segments.date BETWEEN` and the campaign id and order by `metrics.impressions DESC`, then
   the tie-break keys the response is sorted by (ad group or asset group, ad, asset, field type),
   `LIMIT 201`, so which tied rows survive the cap does not depend on Google's order.

- **Missing, never zero or false:** `asset_group_asset` has no performance label, ad, ad group or
  pin at v26, so PMax rows omit `ad_group_id`, `ad_id`, `performance_label`, `pinned_field` and
  `enabled`; `ad_group_ad_asset_view` rows omit `asset_group_id` and `status`. `missing_fields`
  names them.
- **proto3 zero values:** an omitted `enabled` is false and an omitted enum is `UNSPECIFIED`. A
  pin of `UNSPECIFIED` means not pinned and is published as absent.
- **Window:** the account monitor's trailing `days` UTC days, 7..90, default 30.
- **Cap:** 200 rows by impressions, `truncated` when there were more.

## Trust rules

The answer is refused (503) rather than reported in part when any row names another campaign, has
invalid UTF-8, an unpaired surrogate or a repeated key, has no canonical asset id (or ad group and
ad id, or asset group id), repeats an asset in one slot, or has an unreadable or negative metric.

## Guards

Provenance and account checks are the results by channel read's. Any platform but Google Ads is 400
before the orchestrator. No feature flag: nothing but the reads is sent to Google. The live read on
v26 is still to be probed (see #1034).
