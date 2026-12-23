# 2026-12-19 — Google Ads positive keyword add (#926)

**Update** — `add-keyword-targeting` (`POST …/keyword-targeting/additions`) now serves Google Ads
Search campaigns (brief row G28): `keyword_entries` (text, match type, optional Manual CPC bid) are
added to an ad group the campaign row records, named by `ad_group_id` or the campaign's only one.
The create path's keyword rules and the negative add's characters apply; keywords already in the
ad group are `ALREADY_PRESENT` and not sent; each other keyword is its own
`adGroupCriteria:mutate` with its own outcome. Gated by the new `GOOGLE_ADS_KEYWORD_ADD_ENABLED`
(default `"false"`). For the keyword editor on Google Optimize in lfx-self-serve. See
[Google Ads Positive Keyword Add](../architecture/keyword-add-google.md).
