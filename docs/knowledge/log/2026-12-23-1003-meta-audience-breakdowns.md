# 2026-12-23 — Meta country, region, device and hour breakdowns (#1003)

**Update** — `get-meta-ads-audience` takes an optional `dimensions` list (1 to 3 of `age_gender`, `placement`, `country`,
`region`, `device`, `hour`), like the Reddit read. The four new dimensions put their segment in `value`. Without the
parameter the requests and the response are unchanged. The breakdown names are from Meta's reference and not verified
live. See [internal/platform/meta](../code/internal-platform-meta.md).
