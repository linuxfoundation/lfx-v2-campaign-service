# 2026-12-24 — Meta website leads campaigns with a pixel (#1134)

**Update** — `metaConfig.objective: "leads"` with a `pixelId` and a `conversionEvent` now creates an
`OUTCOME_LEADS` campaign whose ad set optimizes for that event on the website, behind
`META_WEBSITE_LEADS_ENABLED` (off by default). Without an event, leads requests are unchanged. The event
is refused with an Instant Form, without a pixel, and with manual bidding. The audience estimate, adding
an ad and the conversions metrics read handle such a campaign. Its `pixelId` needs
`global_marketing_ops` on the create and the estimate. Not verified against a live ad account.
See [internal/platform/meta](../code/internal-platform-meta.md).
