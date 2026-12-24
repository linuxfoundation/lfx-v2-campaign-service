# 2026-12-24 — #1154 Meta dynamic creative on create

**Creation** — `metaConfig.dynamicCreative` makes one ad of up to 10 images and 5 of each text, from which Meta
picks the combination, in place of the variants. Conversions and website leads only. Behind
`META_DYNAMIC_CREATIVE_ENABLED` (default off). `add-meta-ad` refuses such a campaign. Other requests are
unchanged.

Source: Meta's Dynamic Creative and Asset Feed Spec pages, read 2026-12-24. Not verified against a live ad
account. See [internal/platform/meta](../code/internal-platform-meta.md).
