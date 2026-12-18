# 2026-12-17 — #828 Google clicks carry one utm_campaign; the final URL owns utm_source and utm_medium

**Fix** — The Google Ads account tracking template is
`{lpurl}?campaignid=…&utm_term={keyword}&utm_campaign={_utmcampaign}&utm_source=google&utm_medium=ppc&utm_id={campaignid}&hsa_…`
(read-only, 17 Dec). Google appends it after the final URL's query. `buildTaggedFinalURL`
already puts `utm_source=google`, the channel's `utm_medium`, `utm_campaign` (the HubSpot
token, else the event slug or name, #736) and `utm_content` on every final URL, and #476 set the
`utmcampaign` custom parameter to the campaign name. So a click carried `utm_campaign` twice
with two different values, `utm_source` twice, and `utm_medium` as both the channel's and `ppc`.

No campaign create sends the `utmcampaign` custom parameter any more. The preflight refuses a
blank event name, so every final URL always carries its own non-empty `utm_campaign`, and the
parameter could only add a second one. Its plumbing went with it: the `urlCustomParameters`
field on the five campaign-create payloads, `utmCampaignCustomParameters`, and the
`tracking template's utm_campaign left empty: …` step. The template's `utm_campaign` key still
appears on a click, empty, after the final URL's value.

`utm_source` and `utm_medium` stay on the final URL. The final URL's values come first and are
what HubSpot reads, so attribution keeps the channel's medium (`paid-search`, `display`, `cpc`).
Dropping them from the final URL is the only way code could make each appear once, and it would
hand attribution to the template's `ppc` and leave a click with neither wherever the template
does not apply. The remaining duplicates (`utm_source=google`, `utm_medium=ppc`, and
`utm_term={keyword}` after the final URL's campaign-name `utm_term`) are the account template's;
removing them is an account change, not a code one.

Ads reporting is unaffected: lf-dbt's Google URL models read `utm_*` from the ad's `final_url`,
which is unchanged. An empty `utm_campaign=` already in a registration URL is now replaced
like a missing one, so the final URL's value is never blank.

Campaigns created between #476 (3 Nov) and this change keep their `utmcampaign` parameter
in Google, so their clicks still carry the second `utm_campaign` until someone clears it on
each campaign. There is no backfill in code: that is a one-off account cleanup.
