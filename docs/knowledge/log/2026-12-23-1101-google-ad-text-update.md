# 2026-12-23 — Google Ads: change the text of one live ad (#1101)

**Update** — A new read, `get-google-ad-text`, and a new lever, `update-google-ad-text`
(`GET`/`PUT …/campaigns/{id}/google-ad-groups/{adGroupId}/ads/{adId}/text`), read and change one live
Google ad's text in place (C17 step 2, G31). Responsive search ads take headlines with pins,
descriptions and display paths; responsive display ads take headlines, a long headline, descriptions
and a business name; Demand Gen image ads take headlines, descriptions and a business name. Other ad
types are refused by name. The lever reads the ad, applies the create path's text rules to the sent
fields, sends one `ads:mutate` whose mask names only the changed fields, then re-reads. It holds the
campaign's write claim from its read to its re-read, and for the cooldown after an unconfirmed write.
Gated by the new `GOOGLE_ADS_AD_TEXT_UPDATE_ENABLED` (default `"false"`). Not probed live.
