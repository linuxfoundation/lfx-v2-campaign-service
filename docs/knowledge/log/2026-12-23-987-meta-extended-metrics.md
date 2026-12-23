# 2026-12-23 — Meta extended metrics (#987)

**Update** — behind `META_EXTENDED_METRICS_ENABLED` (exact `"true"`, chart `"false"`), `get-campaign-metrics` and the
brief-wide metrics read report `reach`, `frequency`, `landing_page_views` (new attribute) and, for a campaign created
with an instant form, `leads` for Meta. All come from the Insights request already made; a value that cannot be read is
left out, but a repeated key in the response fails the read. The create result now records the form
(`CampaignResult.LeadFormID`), and `leads` is read from that record only, so a campaign created before this change
reports none. The action types are from Meta's reference and not verified live. See
[internal/platform/meta](../code/internal-platform-meta.md).
