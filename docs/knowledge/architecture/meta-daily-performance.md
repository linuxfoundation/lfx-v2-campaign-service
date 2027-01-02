---
type: "Architecture Doc"
title: "Meta Daily Performance"
description: "The daily trend read for Meta campaigns (#1009): one Insights time_increment=1 read of the campaign over trailing days or a start_date..end_date range within Meta's 37 months, served by the same route as LinkedIn's, all or nothing, read live and never persisted."
resource: "internal/dispatch/meta_daily_performance.go"
---

# Meta Daily Performance

`get-campaign-daily-performance` serves Meta campaigns as well as LinkedIn ones (#1009). The route, the
parameters and the response are those of [LinkedIn Daily Performance](linkedin-daily-performance.md);
this page is what differs.

## Request

`GET /{campaignID}/insights?level=campaign&fields=campaign_id,account_id,impressions,clicks,spend,account_currency[,actions]&time_range={"since":…,"until":…}&time_increment=1&limit=500`

- **Provenance:** the ad-set read's guards (`metaAdSetScope`), before Meta is contacted. The recorded ad
  account must be the connection's. The path is not account-scoped, so every row must also name that
  account: a campaign Meta reports under another one is a 409, re-dispatch it. An account-scoped read with
  a campaign filter was not used, because there such a campaign has no rows and looks undelivered.
- **Window:** trailing `days` (7..90, default 30) ending today, UTC, or `start_date`..`end_date`.
  `time_range` includes both dates, so one day is a range. A start on or before the same day 37 months
  ago is a 400: Meta keeps no older insights (`metaReadRange`).
- **Days** are the ad account's own, in its time zone, not UTC days. A day with no delivery is absent.
- **Conversions** follow the metrics read: requested only for a campaign whose conversion event or custom conversion this
  service recorded, and only while `META_CONVERSIONS_METRICS_ENABLED` is on. A day without the action has
  no count (lfx-self-serve#1624). Meta can credit a fraction of a conversion; a day whose count is not whole is left out.
- `leads` and `lead_form_opens` are never set on Meta.

## Refused answers (503)

A repeated key, a missing `data`, a row naming another campaign or no account, a row that is not one day inside the
window, a repeated day, a null, negative or unreadable counter or spend, a currency that is not an ISO
code or changes between rows, and paging that repeats a cursor, has none, or passes 5 pages.

## Not verified live

The request shape is from Meta's Insights reference. No live read has been made.
