# 2026-12-23 — Google Ads: pause or resume one ad group (#1111)

**Update** — A new lever, `toggle-google-ad-group-status`
(`POST …/campaigns/{id}/google-ad-groups/{ad_group_id}/status`), pauses or resumes ONE ad group of a
Google Ads campaign this service created (C17, G31). It reads the campaign, its ads and its ad groups
first, holds the campaign's write claim through the read, the one `adGroups:mutate` and a re-read, and
reports a lost answer or a disagreeing re-read as unconfirmed. A resume passes the campaign resume's
activation gates (recorded serving resources, Display and Demand Gen locations, and an ENABLED keyword
in the Search group). A deliberate pause is recorded on the row (`userPausedAdGroupIds`), and
`toggle-campaign-status` ACTIVE now leaves held groups paused, while enabling their ads beneath them,
after reading Google (ENABLED there, or
every group held, is 409). `list-google-ads` gains `ad_group_deliberately_paused`. Gated by the new
`GOOGLE_ADS_AD_GROUP_STATUS_ENABLED` (default `"false"`). Not probed live.
