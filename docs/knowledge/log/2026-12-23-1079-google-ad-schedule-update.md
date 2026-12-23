# 2026-12-23 — Google Ads: change a live campaign's ad schedule (#1079)

**Update** — A new read, `get-google-ad-schedules`, and a new lever, `update-google-ad-schedules`
(`GET`/`PUT …/campaigns/{id}/google-ad-schedules`), read and set a live Google Ads campaign's ad schedule
(C18 / G30, ad schedule step). The lever reads the AD_SCHEDULE criteria and sends the removes, the bid
modifier updates of kept intervals and the creates in one `campaignCriteria:mutate`, then re-reads.
Intervals follow the create path's rules (`validateAdSchedules`); Demand Gen takes no bid modifier. An
empty list, or `clear_ad_schedules: true`, serves around the clock; an absent list is refused. A paused
interval is refused, and the change holds the campaign's write claim from its read to its re-read, and
for the cooldown after an unconfirmed write. Gated by the new `GOOGLE_ADS_AD_SCHEDULE_UPDATE_ENABLED`
(default `"false"`). Not probed live.
