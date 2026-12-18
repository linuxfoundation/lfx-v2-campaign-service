# 2026-12-18 — #869 Google keyword bids and responsive search ad pins

**Update** — `googleAdsConfig.keywords[].cpcBid` (and `adGroups[].keywords[].cpcBid`) is a
keyword's own manual max CPC, sent as the criterion's `cpcBidMicros`; refused unless the strategy
is `manual-cpc`, on negative keywords, and on duplicates with different bids.
`googleAdsConfig.headlinePins` / `descriptionPins` (and the same on `adGroups[].ads[]`) pin
responsive search ad lines by text to `HEADLINE_1..3` / `DESCRIPTION_1..2`, sent as each
`AdTextAsset`'s `pinnedField`, under Google's every-position-fillable rule. Search only, create
only, no flag; omitted, the payloads are unchanged.

**Why** — Google brief rows G8 and G11: keyword-level bidding and pinning were the two Search
controls the Google Ads UI offers that LFX could not set.
