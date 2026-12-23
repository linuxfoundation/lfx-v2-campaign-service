---
type: "Architecture Doc"
title: "Google Ads Search Terms Read"
description: "The Google Ads search terms read (#935, row G21) behind the Optimize search terms table: one search_term_view query for one campaign (campaign_search_term_view for Performance Max, #1022) over the account monitor's trailing-days window, each term with its delivery and cost, and its targeting status where the view reports one, read live and never persisted."
resource: "internal/service/brief_search_terms.go"
---

# Google Ads Search Terms Read

`GET /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/search-terms?days=30`
(`get-campaign-search-terms`, `campaign_manager` through the RuleSet's `briefs/**`, #935,
Google row G21). Design in `design/search_terms.go` (declared by `searchTermsMethod()`, called
from the briefs service in `design/brief.go`); service in
`internal/service/brief_search_terms.go` (`SearchTermsReader`,
`Orchestrator.ReadCampaignSearchTerms`, `BriefService.GetCampaignSearchTerms`); dispatcher in
`internal/dispatch/googleads_search_terms.go`; client in
`internal/platform/googleads/search_terms.go`.

## The request

Two read-only GAQL searches under the customer the campaign recorded:

1. `SELECT campaign.id, campaign.advertising_channel_type FROM campaign WHERE campaign.id IN (<id>) AND campaign.status IN ('ENABLED', 'PAUSED')`.
   No row is `ErrPlatformCampaignAbsent` (404), as on the Ad Strength read. A row with no channel
   type is 503: the channel type picks the view.
2. `SELECT campaign.id, ad_group.id, customer.currency_code, search_term_view.search_term,
   search_term_view.status, metrics.impressions, metrics.clicks, metrics.cost_micros,
   metrics.conversions FROM search_term_view WHERE segments.date BETWEEN '<start>' AND '<end>' AND
   campaign.id IN (<id>) ORDER BY metrics.impressions DESC LIMIT 201`.
   For a `PERFORMANCE_MAX` campaign (#1022) the second query is instead
   `SELECT campaign.id, customer.currency_code, campaign_search_term_view.search_term,
   metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions FROM
   campaign_search_term_view WHERE ...` with the same filter, order and limit.

- **Window:** the account monitor's: the trailing `days` UTC days ending today
  (`Client.MonitorWindow`), `days` 7..90, default 30.
- **Aggregation:** `segments.date` is filtered but not selected, so Google returns one row per
  (ad group, term) for the whole window (per term for Performance Max). A term that triggered ads in
  two ad groups is two rows.
- **Cap:** 200 rows, by impressions, with one probe row; `truncated` reports more. Google pages
  search results at 10,000 rows and documents no lower cap; the 200 is ours.
- **Status:** `search_term_view.status` (`SearchTermTargetingStatus`, v23): ADDED, EXCLUDED,
  ADDED_EXCLUDED, NONE; anything else or absent is UNKNOWN. `added` and `excluded` are derived
  from it, so a client can hide "Add as negative" on a term that is already excluded.
- **Currency:** `customer.currency_code` from the rows, absent when any row disagrees or
  there are no rows.

## Performance Max (#1022)

`search_term_view` aggregates by ad group and holds no Performance Max data, so a PMax campaign
always read empty before #1022. `campaign_search_term_view` (v26) is campaign-level and covers
Search and PMax, with the same four metrics. It has no ad group and no status attribute, so a PMax
row omits `ad_group_id`, `status`, `added` and `excluded`, and the envelope names them in
`missing_fields` (empty for `search_term_view`); `source` names the view. The query selects no
keyword segment: Google documents that any keyword segment on this view drops every PMax row. One
row per term, so a repeated term is 503. Search, Display and Demand Gen keep the
`search_term_view` query unchanged. The live read on v26 is still to be probed (see #1022).

## Trust rules

The answer is refused (503) rather than reported in part when any row, the probe included, names
another campaign (`assertCampaignInScope`; the customer is shared across foundations), has invalid
UTF-8, an unpaired surrogate or a repeated key (`decodeGuardedRow`, shared with Ad Strength), lacks
its term, or has an unreadable or negative metric. A `search_term_view` row must also carry a
canonical ad group id and be unique per (ad group, term); a Performance Max row is unique per term.
A live campaign row with no channel type is refused too, because the channel type picks the view.

## Guards

Provenance is `get-campaign-ad-strength`'s: a row that does not record its creating customer is
409 (re-dispatch) before the connection is resolved, and a connection that resolves to another
customer is 409, both before Google is searched. Any platform but Google Ads is 400 before the
orchestrator. Errors map as the Ad Strength read's. No feature flag: nothing but the read is sent
to Google.

## Acting on a term

The read changes nothing. Adding a term as a negative is the existing `add-negative-keywords`
(`POST .../negative-keywords`), which adds at campaign level and reports a negative that is already
there as ALREADY_PRESENT.
