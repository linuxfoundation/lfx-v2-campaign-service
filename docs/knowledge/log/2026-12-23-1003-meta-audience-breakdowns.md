# 2026-12-23 — Meta country, region, device and hour breakdowns (#1003)

**Update** — `get-meta-ads-audience` takes an optional `dimensions` list (1 to 3 of `age_gender`, `placement`, `country`,
`region`, `device`, `hour`), like the Reddit read. The four new dimensions put their segment in `value`. Without the
parameter the requests and the response are unchanged. The breakdown names are from Meta's reference and not verified
live. A query string with an invalid escape is a typed 400, not a dropped dimension. See [internal/platform/meta](../code/internal-platform-meta.md).

Also unverified live: whether Meta returns the same region name for two countries. Two such rows in one campaign are
refused as a duplicate (503), and across campaigns they would be summed into one bucket. A project with many regions
could also reach the read's page limit.
