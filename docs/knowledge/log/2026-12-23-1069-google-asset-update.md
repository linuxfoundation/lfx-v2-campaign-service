# 2026-12-23 — Google Ads: change a live campaign's sitelinks, callouts and snippets (#1069)

**Update** — A new read, `get-google-campaign-assets`, and a new lever, `update-google-campaign-assets`
(`GET`/`PUT …/campaigns/{id}/google-campaign-assets`), read and set a live Google Ads campaign's
campaign-level sitelinks, callouts and structured snippets (C19 / G32). Each type sent is its full new
list and goes through the create path's `validateAssetPlan` for the channel (Search and Performance Max
all three, Demand Gen sitelinks only); a type left out is kept; `clear` empties a type. A changed entry is
a new asset and link plus the old link's removal, all in one atomic `googleAds:mutate` with the adds
first; new sitelinks are UTM-tagged as at create from the brief. Links Google created itself are never
removed, a paused link of a changed type is refused, and the change holds the campaign's write claim from
its read to its re-read. Gated by the new `GOOGLE_ADS_ASSET_UPDATE_ENABLED` (default `"false"`). Not
probed live.
