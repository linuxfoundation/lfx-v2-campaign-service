# 2026-12-24 — Meta campaigns that optimize for a custom conversion (#1139)

**Update** — `metaConfig.customConversionId` makes a create with the `conversions` or `leads` objective
optimize for a custom conversion instead of a pixel's event, behind `META_CUSTOM_CONVERSION_ENABLED` (off
by default, the only flag it needs). The ad set's promoted object is the id alone. It is refused beside
`pixelId`, `conversionEvent`, `leadFormId`, manual bidding or a boost, and it needs
`global_marketing_ops`. The conversions metric counts that custom conversion, and the audience estimate
and adding an ad handle such a campaign. Without the field, requests are unchanged. The payload rests on
third-party reports: Meta's docs do not confirm it, and it is not verified against a live ad account.
See [internal/platform/meta](../code/internal-platform-meta.md).
