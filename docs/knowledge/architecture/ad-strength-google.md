---
type: "Architecture Doc"
title: "Google Ads Ad Strength Read"
description: "The Google Ads Ad Strength read: a live, never-persisted per-campaign read of Google's rating and suggestions for every live ad and Performance Max asset group, scoped to one owned campaign with every row checked against it, provenance and account identity proven before Google is contacted."
resource: "internal/service/brief_ad_strength.go"
---

# Google Ads Ad Strength Read

`GET /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/ad-strength`
(`get-campaign-ad-strength`, #768).

## Why

This service creates every Google campaign PAUSED. Google shows Ad Strength in its own UI only,
so an operator working from LFX never saw the rating before enabling a campaign. The ad copy
rules say to keep fixing the ads until the rating is EXCELLENT. This read returns the rating,
and Google's own suggestions for raising it, for one campaign the caller owns.

## Shape

- **Layers:** service `BriefService.GetCampaignAdStrength`, then orchestrator
  `ReadCampaignAdStrength` (optional `AdStrengthReader` capability, metrics timeout,
  instrumented as `read_ad_strength`), then dispatcher `GoogleAdsDispatcher.ReadAdStrength`,
  then client `googleads.(*Client).GetAdStrength`.
- **Campaign check first:** `SELECT campaign.id FROM campaign`, scoped, `ENABLED`/`PAUSED`. No
  row means Google no longer holds the campaign live (deleted, or removed: removal does not change
  its ads' status), and the read is a 404 via `domain.ErrPlatformCampaignAbsent`, as the settings
  readback reports it, never an empty rating. More than one row, or a foreign one, is a 503.
- **GAQL:** then two searches, each filtered on `campaign.id IN (<id>)` and on
  `ENABLED`/`PAUSED` status, ordered, `LIMIT 51` (one probe row past the cap of 50):
  - `FROM ad_group_ad`: `ad_strength`, `action_items` and, since #814,
    `policy_summary.approval_status` / `review_status` (returned as `approval_status` /
    `review_status`, each through its v23 enum with `UNKNOWN` for anything else, absent when
    Google sent none). Covers Search RSA, Display RDA and Demand Gen ads.
  - `FROM asset_group`: `ad_strength`. Covers Performance Max. It runs for every campaign
    and returns nothing for non-PMax ones.
- **Strength values:** `ad_strength` passes through Google's `AdStrengthEnum`. A value
  outside it becomes `UNKNOWN`, so the closed API enum cannot fail a response. A missing
  value stays absent ("not rated"), never `POOR`.

## Guards

- **Ownership:** the (project, brief, campaign) row. Any platform other than Google Ads is
  400 before the orchestrator runs.
- **Unprovisioned:** a row with no platform campaign id is 409, without contacting Google.
- **Provenance and account:** the `ReadSettings` order. A row that records no creating
  customer fails closed before the connection is resolved. A recorded customer that differs
  from the connection's is refused after the resolve. Both are 409.
- **Tenancy:** the customer is shared across foundations, so every returned row, including the
  truncation probe, must name the requested campaign (`assertCampaignInScope`). If one does
  not, the whole read fails with 503.
- **Decode:** malformed UTF-8, an unpaired surrogate escape, a duplicate key or a missing id
  each fail the read with 503. Names and suggestions are shown to an operator, so a row that
  cannot decode intact is refused.

## Consumer

LFX Self Serve shows the rating on the Implement tab's "Already created" table, for Google rows.
