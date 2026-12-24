# 2026-12-24 — Meta audience estimate (#1128)

**Creation** — `POST /projects/{project_id}/meta-ads/audience-estimate` answers Meta's estimated audience
size for the targeting a create would send, behind `META_AUDIENCE_ESTIMATE_ENABLED` (off by default). It
takes the create's `metaConfig` and uses the create's own checks and targeting code, then makes one read
of the ad account's `delivery_estimate`. An estimate that is not ready, or that has no size, says so and
carries no number. The field names are from Meta's docs and SDK and not verified live. See
[internal/platform/meta](../code/internal-platform-meta.md).
