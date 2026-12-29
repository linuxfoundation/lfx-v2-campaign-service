# 2026-12-30 — Reddit customer lists (#1214)

**Creation** — `POST /projects/{project_id}/reddit-ads/customer-lists` (`create-reddit-ads-customer-list`) makes an empty
customer list audience, and `POST /projects/{project_id}/reddit-ads/customer-list-changes`
(`change-reddit-ads-customer-list`) adds or removes people by the SHA-256 hash of their email, behind
`REDDIT_CUSTOMER_LISTS_ENABLED` (off by default) and for `global_marketing_ops` only. No hash is stored or logged. Who asked is recorded in
`platform_action_log` before Reddit is called. Built
from Reddit's API description, not verified live. See
[Reddit Custom Audiences](../architecture/reddit-custom-audiences.md).
