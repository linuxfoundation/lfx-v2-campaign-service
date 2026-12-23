# 2026-12-23 — Google Ads: pause or resume one ad, and list a campaign's ads (#1021)

**Update** — A new lever, `toggle-google-ad-status`
(`POST …/campaigns/{id}/google-ad-groups/{ad_group_id}/ads/{ad_id}/status`), pauses or resumes ONE ad
of a Google Ads campaign (C17 step 1, G31). It reads the campaign's ads first (the ad must be under the
named ad group of this campaign), sends one status-only `adGroupAds:mutate`, and says when the ad group
is left with no active ad. A new read, `list-google-ads`, lists each ad with its status and
`deliberately_paused`. A deliberate pause is recorded on the row (`userPausedAdGroupAdIds`) under the
LinkedIn, Reddit and Meta levers' record rules, and `toggle-campaign-status` ACTIVE now leaves held ads
paused after reading Google to prove it (ENABLED there, or every ad held, is 409; nothing written).
Gated by the new `GOOGLE_ADS_AD_STATUS_ENABLED` (default `"false"`). Not probed live.
