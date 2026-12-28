# 2026-12-29 — Meta conversions pixel behind global_marketing_ops (#1171)

**Update** — with `META_CONVERSIONS_PIXEL_ROLE_ENABLED` at exactly `"true"` (off by default),
`metaConfig.pixelId` on the `conversions` objective needs `global_marketing_ops` on the create and the
audience estimate, as it already does on a website leads campaign. Off, nothing changes. On, callers
without the role can no longer create conversions campaigns, because that objective needs a pixel or a
custom conversion and there is no default pixel. Self-serve must tell them so before the flag goes on.
See [internal/platform/meta](../code/internal-platform-meta.md).
