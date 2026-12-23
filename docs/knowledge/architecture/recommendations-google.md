---
type: "Architecture Doc"
title: "Google Ads Recommendations Read"
description: "The Google Ads recommendations read and change (#1098, C30): one campaign's optimization score and weight and Google's recommendations for it (resource name, type, dismissed flag and impact estimate), every figure Google did not give left absent, read live and never persisted; and a gated apply (KEYWORD only, no bid) or dismiss (any type) of one of them, sent once and read back."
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

## Apply or dismiss (part 2)

`POST .../campaigns/{campaign_id}/recommendations/changes` (`change-google-recommendation`), body
`{recommendation_resource_name, action}`, gated by `GOOGLE_ADS_RECOMMENDATIONS_APPLY_ENABLED` (400
while off, before Google is contacted). Dispatcher in
`internal/dispatch/googleads_recommendation_change.go`; client in
`internal/platform/googleads/recommendation_apply.go`; service in
`internal/service/brief_google_recommendation_change.go`.

- **Ownership:** the campaign's provenance and customer, creation evidence, a status that is not
  REMOVED, then the recommendation read by its resource name, which must name this campaign.
- **Allowlist:** apply is for `KEYWORD` only, the change the keyword add (G28) already makes: Search,
  an ad group the row records, a keyword `ValidateKeywordAdditions` accepts, not already in the ad
  group, and `GOOGLE_ADS_KEYWORD_ADD_ENABLED` on. The campaign must bid automatically
  (`KeywordBidIsInert`: maximize clicks or conversions, target CPA, conversion value or target ROAS):
  Google may give an apply without `cpcBidMicros` the recommendation's keyword bid, which only
  automated bidding ignores, so a MANUAL_CPC campaign is refused (409) until the probe settles it. It is sent with the ad group and match type and NO
  `cpcBidMicros`, so the ad group's bidding applies. Every other type is refused (400), including the
  budget types and every bidding opt-in or target change. Dismiss works for any type; an already
  dismissed one is answered with no call.
- **Send once, then read back:** one `recommendations:apply` or `recommendations:dismiss` operation.
  The keyword must read back ENABLED in the ad group, or the recommendation dismissed or gone; a
  re-read that fails or disagrees is UNCONFIRMED (503), as is an ambiguous answer.
- **Write claim:** the service holds the campaign's claim from the read through the re-read, and for
  `unconfirmedLockCooldown` after an unconfirmed change. A second change meanwhile is 409.

## Unverified until probed

The read is built to Google's documented v26 shape and has not been run against a live account:
that `recommendation.campaign` is filterable, that `recommendation.impact` is selectable whole,
whether dismissed recommendations are returned without a `dismissed` filter, and whether
`recommendation.type` and `recommendation.resource_name` are sortable (for a stable truncated set).
For part 2: the `recommendations:apply` body with `keyword {adGroup, matchType}` and no bid, and
`recommendations:dismiss`, on a paused test campaign. Also whether a
resource-name read returns a DISMISSED recommendation without a `recommendation.dismissed` filter;
if Google hides it, `ALREADY_DISMISSED` and the dismissed apply refusal answer 404 instead (safe).
