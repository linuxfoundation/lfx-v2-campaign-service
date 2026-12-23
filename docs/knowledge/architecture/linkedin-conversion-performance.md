---
type: "Architecture Doc"
title: "LinkedIn Conversion Performance"
description: "The LinkedIn per-conversion-rule read (#938) behind the Optimize tab's conversions-by-rule breakdown: one Ad Analytics pivot=CONVERSION request for one campaign, filtered by the campaign and its recorded ad account, over the account monitor's trailing-days window or a start_date..end_date range (#984), with the rule names from the account's conversion rules and the account's currency, read live and never persisted."
resource: "internal/service/brief_conversion_performance.go"
---

# LinkedIn Conversion Performance

`GET /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/conversion-performance?days=30`
(`get-campaign-conversion-performance`, `campaign_manager` through the RuleSet's `briefs/**`, #938,
LinkedIn row L17). The twin of [LinkedIn Creative Performance](linkedin-creative-performance.md).
Design in `design/conversion_performance.go` (declared by `conversionPerformanceMethod()`, called
from the briefs service in `design/brief.go`); service in
`internal/service/brief_conversion_performance.go` (`ConversionPerformanceReader`,
`Orchestrator.ReadCampaignConversionPerformance`, `BriefService.GetCampaignConversionPerformance`);
dispatcher in `internal/dispatch/linkedin_conversion_performance.go`; client in
`internal/platform/linkedin/conversion_performance.go`.

## The requests

1. One Analytics-finder call, no pagination (the finder documents none):
   `q=analytics&pivot=CONVERSION&timeGranularity=ALL&dateRange=(…)&campaigns=List(urn:li:sponsoredCampaign:<id>)&accounts=List(urn:li:sponsoredAccount:<id>)&fields=<conversionAnalyticsFields>`.
   The fields are `externalWebsiteConversions`, `externalWebsitePostClickConversions`,
   `externalWebsitePostViewConversions`, `conversionValueInLocalCurrency` and `pivotValues`, all
   documented in the li-lms-2026-11 Ads Reporting schema; nothing undocumented is projected, since
   at 202611 one unknown projected field fails the whole read (#580).
2. Only when a rule was reported: the account's conversion rules (`ListConversionRules`, the create
   picker's read, bounded at 3 s) for the names, best-effort. A failed read, or a rule the list does
   not hold, leaves `rule_name` absent.
3. The ad account's currency (`linkedInCostCurrency`), best-effort, for `conversion_value`.

## Trust rules

The answer is refused (503, `ErrConversionPerformanceUntrusted`) rather than reported in part when it
repeats a key (identityjson, case-folded too), offers a `next` page or a `paging` block of an
unexpected shape, reaches LinkedIn's 15,000-element ceiling, or has an element with other than one
pivot value, a pivot value that is not `urn:lla:llaPartnerConversion:<positive long>` or repeats a
rule, or a count that is not a whole non-negative JSON number. An omitted or explicit-null count or
value is published absent (not measured), never 0; a value that would not parse is absent too, the
creative read's spend rule. A rule with nothing to report is absent (LinkedIn omits it).

## Guards

Provenance is `get-campaign-creative-performance`'s: canonical platform id, a recorded creation
account (else 409, re-dispatch), and the connection's account must be that account (else 409), all
before LinkedIn is contacted. Any platform but LinkedIn is 400 before the orchestrator. No feature
flag: nothing but reads is sent to LinkedIn.

**Custom range (#984):** `start_date` and `end_date` replace `days` with the same rules as the
creative read ([linkedin-creative-performance](linkedin-creative-performance.md)), through
`CampaignConversionPerformanceRange`.
