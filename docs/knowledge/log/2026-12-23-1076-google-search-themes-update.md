# 2026-12-23 — Google Ads: change a live PMax asset group's search themes (#1076)

**Update** — A new read, `get-google-search-themes` (`GET …/campaigns/{id}/google-search-themes`), lists a
Performance Max campaign's asset groups with their search themes, and a new lever,
`update-google-search-themes` (`PUT …/campaigns/{id}/google-asset-groups/{asset_group_id}/search-themes`),
sets one asset group's themes (C20 / G33, search theme step). The lever reads the group's themes and sends
what to remove and what to create in one `assetGroupSignals:mutate`, then re-reads. Themes follow the
create path's rules (`validateSearchThemes`, now shared), including at most 50 per group. An empty list, or
`clear_search_themes: true`, removes every theme; an absent list is refused. The audience signal is left
alone, and the change holds the campaign's write claim from its read to its re-read. Gated by the new
`GOOGLE_ADS_PMAX_SEARCH_THEMES_UPDATE_ENABLED` (default `"false"`). Not probed live.
