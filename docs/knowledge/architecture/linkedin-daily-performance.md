---
type: "Architecture Doc"
title: "LinkedIn Daily Performance"
description: "The LinkedIn daily trend read (#984): one Ad Analytics pivot=CAMPAIGN, timeGranularity=DAILY request for one campaign, filtered by the campaign and its recorded ad account, over trailing days or a start_date..end_date range within LinkedIn's 6 months of daily data, refusing any answer that could be cut off at the 15,000-element ceiling, read live and never persisted."
resource: "internal/service/brief_daily_performance.go"
---

# LinkedIn Daily Performance

The same route serves Meta campaigns (#1009); see [Meta Daily Performance](meta-daily-performance.md).

`GET /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/daily-performance?start_date=…&end_date=…`
(`get-campaign-daily-performance`, `campaign_manager` through the RuleSet's `briefs/**`, #984,
LinkedIn row LC16). A sibling of [LinkedIn Creative Performance](linkedin-creative-performance.md),
with the same provenance guards and the same window rules (`resolveLinkedInReadWindow`,
`refuseBlankReadRange`).

## Request

`q=analytics&pivot=CAMPAIGN&timeGranularity=DAILY&dateRange=(start:…,end:…)&campaigns=List(<campaign urn>)&accounts=List(<account urn>)&fields=<monitorAnalyticsFields>,dateRange`

- **Window:** trailing `days` (7..90, default 30) ending today, UTC, or `start_date`..`end_date`.
  LinkedIn keeps daily data for 6 months, so a start on or before the same day 6 months ago is a 400.
- **Days:** each element's `dateRange` names its day. A day with no delivery is absent.

## Refused answers (503)

LinkedIn caps a response at 15,000 elements with no paging. A response at the ceiling could be cut
off, so it is refused rather than returned in part. Also refused: a next page, a repeated key, an
element naming another campaign or none, a `dateRange` that is missing, not a real day, longer than
a day, outside the window or repeated, a null or negative count, and clicks without impressions.

## Response

`days`, `window_start`, `window_end`, `currency`, `read_at`, and `daily`: one row per day, oldest
first, with `date`, `impressions`, `clicks`, `ctr`, and `spend`, `conversions`, `leads`,
`lead_form_opens` (each absent when not measured, never 0). Read-only, no flag.
