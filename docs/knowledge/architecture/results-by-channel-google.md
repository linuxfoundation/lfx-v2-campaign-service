---
type: "Architecture Doc"
title: "Google Ads Results by Channel Read"
description: "The Google Ads results by channel read (#1026, C12b): one Performance Max or Demand Gen campaign's impressions, clicks, cost and conversions per Google network (segments.ad_network_type), each with a readable label, over the account monitor's trailing-days window, read live and never persisted."
resource: "internal/service/brief_results_by_channel.go"
---

# Google Ads Results by Channel Read

`GET /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/results-by-channel?days=30`
(`get-campaign-results-by-channel`, `campaign_manager` through the RuleSet's `briefs/**`, #1026).
Design in `design/results_by_channel.go`; service in `internal/service/brief_results_by_channel.go`;
dispatcher in `internal/dispatch/googleads_results_by_channel.go`; client in
`internal/platform/googleads/results_by_channel.go`.

## The request

Two read-only GAQL searches under the customer the campaign recorded:

1. `SELECT campaign.id, campaign.advertising_channel_type FROM campaign WHERE campaign.id IN (<id>) AND campaign.status IN ('ENABLED', 'PAUSED')`
   (`readLiveCampaign`, shared with the search terms read). No row is 404. A type other than
   `PERFORMANCE_MAX` or `DEMAND_GEN` is 400 (`ErrResultsByChannelUnsupported`), never an empty list.
   A row with no type is 503.
2. `SELECT campaign.id, customer.currency_code, segments.ad_network_type, metrics.impressions,
   metrics.clicks, metrics.cost_micros, metrics.conversions FROM campaign WHERE segments.date
   BETWEEN '<start>' AND '<end>' AND campaign.id IN (<id>) ORDER BY metrics.impressions DESC LIMIT 51`.
   Ties on impressions are ordered by network.

- **Window:** the account monitor's trailing `days` UTC days, 7..90, default 30.
- **Networks:** `network` is Google's `AdNetworkType` as sent, an open set. `label` maps the v26
  values (CONTENT is Display, MIXED is Cross-network, GOOGLE_OWNED_CHANNELS is historical). A
  value this service does not know keeps its own name as its label and is never dropped. An
  absent segment is `UNSPECIFIED` (proto3 JSON omits the zero value).
- **Currency:** `customer.currency_code` from the rows, absent when any row disagrees or there are
  no rows.

## Trust rules

The answer is refused (503) rather than reported in part when any row names another campaign, has
invalid UTF-8, an unpaired surrogate or a repeated key, repeats a network, has an unreadable or
negative metric, or the read returns more than 50 rows (the enum has about a dozen values; the query asks for 51).

## Guards

Provenance and account checks are the search terms read's. Any platform but Google Ads is 400
before the orchestrator. No feature flag: nothing but the reads is sent to Google. The live read
on v26 is still to be probed (see #1026).
