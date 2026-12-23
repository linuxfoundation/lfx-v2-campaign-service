---
type: "Architecture Doc"
title: "Google Ads Recommendations Read"
description: "The Google Ads recommendations read (#1098, C30 part 1): one campaign's optimization score and weight from the campaign row and Google's recommendations for it (resource name, type, dismissed flag and impact estimate) from the recommendation resource filtered on recommendation.campaign, every figure Google did not give left absent, read live and never persisted."
resource: "internal/service/brief_recommendations.go"
---

# Google Ads Recommendations Read

`GET /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/recommendations`
(`get-campaign-recommendations`, `campaign_manager` through the RuleSet's `briefs/**`, #1098, gap G35).
Design in `design/recommendations.go`; service in `internal/service/brief_recommendations.go`;
dispatcher in `internal/dispatch/googleads_recommendations.go`; client in
`internal/platform/googleads/recommendations.go`.

## The request

Two read-only GAQL searches under the customer the campaign recorded, after the placements read's
provenance and customer guards:

1. `SELECT campaign.id, campaign.advertising_channel_type, campaign.optimization_score,
   campaign.optimization_score_weight, customer.currency_code FROM campaign WHERE campaign.id IN
   (<id>) AND campaign.status IN ('ENABLED', 'PAUSED')`. No row is 404. Any campaign type is served.
2. `SELECT recommendation.resource_name, recommendation.type, recommendation.campaign,
   recommendation.dismissed, recommendation.impact FROM recommendation WHERE
   recommendation.campaign = 'customers/<customer>/campaigns/<id>' LIMIT 101`.

- **Absent, never zero:** the optimization score is not computed for every campaign, and the
  impact metrics are proto3 `optional`. Whatever Google leaves out is absent on the wire.
- **Trust:** every row's `recommendation.campaign` must be this customer's campaign, every
  resource name `customers/<customer>/recommendations/<id>`, no resource name twice, the score in
  0..1, and every figure finite and non-negative. Anything else is 503.
- **Cap:** at most 100 rows, ordered by type then resource name; `truncated` when Google had more.
  The query has no `ORDER BY` until sortability is probed, so a truncated read is the first 100
  Google returned, not the first 100 in that order.
- **Unknown types** pass through as sent (an open set); an absent type is `UNSPECIFIED`.

Applying or dismissing a recommendation is part 2 of #1098, behind its own flag.

## Unverified until probed

The read is built to Google's documented v26 shape and has not been run against a live account:
that `recommendation.campaign` is filterable, that `recommendation.impact` is selectable whole,
whether dismissed recommendations are returned without a `dismissed` filter, and whether
`recommendation.type` and `recommendation.resource_name` are sortable (for a stable truncated set).
