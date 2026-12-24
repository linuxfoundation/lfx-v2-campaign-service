# 2026-12-23 — Google Ads: add an ad group to a live Search campaign (#1116)

**Update** — A new lever, `add-google-ad-group` (`POST …/campaigns/{id}/google-ad-groups`), adds ONE
ad group to a live Google Ads Search campaign this service created (C17 step 3, G31). It checks the
name, bid, keywords and 1-3 responsive search ads by the campaign create's rules, reads the campaign
(SEARCH, not REMOVED), its ad groups (no duplicate name, under 20) and its ads' final URL (exactly
one, which the new ads copy), then creates the group PAUSED with its ads ENABLED inside it and its
keywords through `createAdGroupAndAd`. The group is recorded in the row's `adGroups` and on its
deliberate-pause record, so a campaign resume leaves it PAUSED and it goes live through
`toggle-google-ad-group-status` (#1111). Display and Demand Gen are follow-ups. Gated by the new
`GOOGLE_ADS_AD_GROUP_ADD_ENABLED` (default `"false"`). Not probed live.
