# 2026-12-21 — Google Ads negative keyword removal and shared list attach / detach (#955)

**Update** — Google row G29: `get-google-campaign-negatives` reads a Google campaign's negative
keyword criteria and attached shared negative keyword lists; `remove-google-negative-keywords`
removes negative keyword criteria the campaign holds; `change-google-shared-negative-lists`
attaches or detaches shared negative keyword lists (global_marketing_ops only). Each write is one
atomic mutate after reads prove every item is the campaign's. The writes are gated by the new
`GOOGLE_ADS_NEGATIVE_KEYWORD_REMOVE_ENABLED` (default `"false"`). For the negatives editor on Google
Optimize in lfx-self-serve. See [Google Ads Negative Keyword Edits](../architecture/negative-edits-google.md).
