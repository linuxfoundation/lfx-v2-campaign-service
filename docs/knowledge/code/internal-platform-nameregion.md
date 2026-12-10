---
type: "Go Package"
title: "internal/platform/nameregion"
description: "The one country-to-region table behind the Region segment of the Meta, Reddit, LinkedIn, X and Microsoft campaign names: an ISO code or a country name to NA, EMEA, APAC, India or LATAM, and Global when no targeted country is listed."
resource: "internal/platform/nameregion"
tags:
  - platform-client
  - campaign-naming
  - go-package
timestamp: "2026-12-09T00:00:00Z"
---

# internal/platform/nameregion

The Region segment (3) of the 8-segment campaign name lf-dbt parses by position comes from one table
(#726), so every platform reports a country under one region:

- `OfCodes(codes)` is the segment for Meta, Reddit and, since #728, X, which receive ISO 3166-1 alpha-2 codes: the
  region of the first code the table lists, `Global` when no country is targeted or none is listed.
  Since #731 Microsoft Ads uses it too, as the LAST segment of its differently shaped name
  (`LFX | Search Campaign | … | <region>`), so no earlier segment of that name moves. `All()` lists
  the vocabulary in a fixed order, for Microsoft's find-first to check a name under every region.
- `OfCode(code)` and `OfName(name)` look one country up by code or by name (case and surrounding
  space ignored). LinkedIn maps its ten resolved URNs to codes (`linkedinGeoCountry`) and any other
  target by its LinkedIn location name (`linkedinLabelRegion`, #720). Unlike `OfCodes`, LinkedIn's
  `linkedinRegion` reads only its first target with a URN, so an unlisted first target is `Global`
  there even when a later one is listed; that is #720's behaviour, kept unchanged.

The table covers every country self-serve's `BRIEF_GEO_REGION` (lfx-self-serve#6865) may suggest,
its regions folded into the name vocabulary self-serve's Google convention name writes
(`CAMPAIGN_NAME_REGION_BY_COUNTRY`, #697): north-america NA, south-america LATAM, europe, the middle
east and africa EMEA, east-asia-pacific APAC, India its own region and the rest of south-asia APAC.
Japan is APAC, as Meta, Reddit and LinkedIn have always named it; only Google's convention writes
`Japan`. A test checks every `BRIEF_GEO_REGION` country against its folded region.

Before #726 Meta and Reddit each kept a 22-country `geoToRegion`, so Portugal, Poland, Ireland and
most other countries were named `Global`. A country those maps listed keeps its region, so only names
that read `Global` change. Neither platform looks a campaign up by this name on create (Reddit never
does; Meta only with `ReconcileByName`, which no caller sets), so the change cannot split a retry.

X joined in #728: before, its names always read `Global`. Unlike Meta and Reddit, X reuses a
campaign by this name on every create (`findCampaignByName`), so its create also looks the
pre-#728 `Global` name up when the new name finds nothing, and reuses that campaign under it.
