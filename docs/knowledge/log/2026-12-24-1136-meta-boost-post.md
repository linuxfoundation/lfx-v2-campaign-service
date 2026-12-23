# 2026-12-24 — Promote an existing Page post on Meta (#1136)

**Update** — `metaConfig.format: "boost"` with `boostPost` makes one paused campaign, ad set and ad that
promote an existing post of the connection's Page, behind `META_BOOST_POST_ENABLED` (off). The post is read
before anything is created, and inputs an existing post cannot carry are refused. A create without the
field sends the same requests as before. Built from Meta's docs and not verified against a live account. See
[Meta Boost Ads](../architecture/meta-boost-ads.md).
