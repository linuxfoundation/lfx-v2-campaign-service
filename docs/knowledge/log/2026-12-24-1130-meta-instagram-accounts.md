# 2026-12-24 — List the Instagram accounts a Meta create can use (#1130)

**Update** — New read `list-meta-instagram-accounts` (`GET /projects/{p}/meta-ads/instagram-accounts`,
`global_marketing_ops`, no flag) for picking `metaConfig.instagramUserId`, which had to be copied from
Meta by hand. It reads the ad account's `instagram_accounts` edge (`id`, `username`), resolving the
connection as a create does, and is all or nothing like `list-meta-pixels`. The create still does not
check the chosen id. The edge comes from Meta's reference and is not verified against a live account.
See [internal/platform/meta](../code/internal-platform-meta.md).
