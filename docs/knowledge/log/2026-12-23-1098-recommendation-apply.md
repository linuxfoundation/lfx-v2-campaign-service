# 2026-12-23 — Google Ads recommendation apply or dismiss (#1098)

**Creation** — `change-google-recommendation` (`POST .../briefs/{brief_id}/campaigns/{campaign_id}/recommendations/changes`)
applies or dismisses one Google recommendation on a live campaign this service created, behind the
new `GOOGLE_ADS_RECOMMENDATIONS_APPLY_ENABLED` (default `"false"`). Apply is for KEYWORD only, into
an ad group the row records, with no bid, and also needs `GOOGLE_ADS_KEYWORD_ADD_ENABLED`; budget and
bidding types are refused. Any type may be dismissed. One call, sent once, then a read back; the
write claim is held through it and for the cooldown when unconfirmed. Not yet probed. See
[Google Ads Recommendations Read](../architecture/recommendations-google.md).
