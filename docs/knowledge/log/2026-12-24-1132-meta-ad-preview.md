# 2026-12-24 — Preview an existing Meta ad (#1132)

**Update** — New read `get-meta-ad-preview`
(`GET .../campaigns/{id}/meta-ad-sets/{ad_set_id}/ads/{ad_id}/preview?format=…`, `campaign_manager`, no
flag). It proves the ad is the campaign's, reads Meta's preview for one of seven formats, and returns only
the checked iframe address and size, never Meta's HTML. The address may grant access to the preview, so it
is not logged or stored and the response is `no-store`. Built from Meta's docs and not verified against a
live account. See [Meta Ad Preview](../architecture/meta-ad-preview.md).
