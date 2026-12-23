---
type: "Architecture Doc"
title: "LinkedIn Creative Performance"
description: "The LinkedIn per-creative performance read (#917) behind the Monitor's creative table: one Ad Analytics pivot=CREATIVE request for one campaign, filtered by the campaign and its recorded ad account, over the account monitor's trailing-days window or a start_date..end_date range (#984), with its field set and currency, read live and never persisted."
resource: "internal/service/brief_creative_performance.go"
---

# LinkedIn Creative Performance

`GET /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/creative-performance?days=30`
(`get-campaign-creative-performance`, `campaign_manager` through the RuleSet's `briefs/**`, #917,
LinkedIn row L16). Design in `design/creative_performance.go` (declared by
`creativePerformanceMethod()`, called from the briefs service in `design/brief.go`); service in
`internal/service/brief_creative_performance.go` (`CreativePerformanceReader`,
`Orchestrator.ReadCampaignCreativePerformance`, `BriefService.GetCampaignCreativePerformance`);
dispatcher in `internal/dispatch/linkedin_creative_performance.go`; client in
`internal/platform/linkedin/creative_performance.go`.

## The request

One Analytics-finder call, no pagination (the finder documents none):

`q=analytics&pivot=CREATIVE&timeGranularity=ALL&dateRange=(start:…,end:…)&campaigns=List(urn:li:sponsoredCampaign:<id>)&accounts=List(urn:li:sponsoredAccount:<id>)&fields=<monitorAnalyticsFields>`

- **Window:** the account monitor's — the trailing `days` UTC days ending today
  (`ListAccountCampaignsWithTotals`), `days` 7..90, default 30. Or, with `start_date` and
  `end_date` instead of `days` (#984), exactly those UTC days (`CampaignCreativePerformanceRange`).
  The service refuses one date alone, a range that does not end after it starts (LinkedIn's
  `dateRange.end` must be after the start, so at least 2 days), a `days` that is not the range's length, an end after today,
  and a start on or before the same day 6 months back (clamped to a shorter month's end), all 400 before LinkedIn is read: with
  `timeGranularity=ALL` LinkedIn rounds a date outside its 6-month daily retention to the month,
  so it would answer for other days (`resolveLinkedInReadWindow`). Reach is still read only for a
  window of up to 92 days. The conversion-performance read takes the same range.
  The routes refuse a blank `start_date=` or `end_date=` and an invalid escape with the typed 400
  (`refuseBlankReadRange` in `cmd/campaign-service`), since Goa decodes a blank value as omitted.
- **Fields:** `monitorAnalyticsFields`, the constant the account monitor's pivot=CAMPAIGN read
  projects (impressions, clicks, costInLocalCurrency, externalWebsiteConversions, oneClickLeads,
  oneClickLeadFormOpens, the engagement counts of #931, pivotValues), decoded by the same
  `decodeAnalyticsPivotRows`. So a
  creative's row and its campaign's monitor row measure the same things in the same units.
- **Scope:** both facets, as the audience read's per-campaign requests: on a shared account the
  campaign facet is what confines the answer to this one campaign.
- **Currency:** spend is costInLocalCurrency; `currency` is read from the ad account
  (`CachedAccountCurrency`, via `linkedInCostCurrency`) after the creatives answered, and a failed
  read leaves it absent without failing them.

## Trust rules

The answer is refused (503, `ErrCreativePerformanceUntrusted`) rather than reported in part when it
repeats a key (identityjson), offers a `next` page or a `paging` block of an unexpected shape, reaches LinkedIn's 15,000-element ceiling, or
has an element with a null or negative impressions or clicks count, clicks without impressions, other than one pivot value, or a pivot value that is not `urn:li:sponsoredCreative:<positive long>` or repeats a
creative. A creative that did not deliver is absent (LinkedIn omits it); clients match rows to the
campaign's creatives by `creative_id`. An explicit null or unparseable spend is published absent (an omitted one reads as 0, as on the
account monitor), an unreported conversions, leads or form-opens count absent, never 0; `ctr` is percent, the monitor rows' unit.

## Engagement, reach and frequency (#931)

Each row carries `engagement` (video views and completions, landing page clicks, total
engagements, document 25% reads and completions) on the account monitor's terms, absent when
nothing was measured. Where `LINKEDIN_ADS_REACH_ENABLED` is `"true"`, `FillCreativeReach` makes one
more pivot=CREATIVE call with the same facets and window projecting `approximateMemberReach`, and
sets `reach` and `frequency` (impressions / reach). It is best-effort on the account monitor's
rules (see [Account Monitor Endpoints](account-monitor-endpoints.md)): it never fails the read.
Where `LINKEDIN_ADS_MEMBER_METRICS_ENABLED` is `"true"`, `FillCreativeMemberCounts` does the same
for `memberFollows` and `memberProfileClicks` (#1008), setting `member_follows` and
`member_profile_clicks`, each absent when LinkedIn reports no count for the creative.

## Guards

Provenance is `get-campaign-targeting`'s: the row's platform id must be canonical, it must record
its creation account (else 409, re-dispatch), and the connection's account must be that account
(else 409), all before LinkedIn is contacted. Any platform but LinkedIn is 400 before the
orchestrator. Errors map as `get-campaign-ad-strength`'s. No feature flag: nothing but the read is
sent to LinkedIn, like the account monitor and metrics reads.

## Why not in the account monitor

The legacy BFF read pivot=CREATIVE per campaign on every monitor load. This is on demand, one
campaign at a time, so the monitor's cost does not grow with the number of campaigns; the monitor
keeps the creatives finder read it already makes for counts and review status (#693, #874).
