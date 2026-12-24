# 2026-12-24 — List the Meta ad account's custom conversions (#1138)

**Update** — New read `list-meta-custom-conversions` (`GET /projects/{p}/meta-ads/custom-conversions`,
`global_marketing_ops`, no flag). It reads the `customconversions` edge of the ad account a create uses
and is all or nothing like `list-meta-pixels`. Archived and unavailable custom conversions are listed
with their state, and a value Meta did not report is absent rather than false. The edge comes from Meta's
reference and is not verified against a live account. See
[internal/platform/meta](../code/internal-platform-meta.md).
