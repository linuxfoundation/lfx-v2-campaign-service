# 2026-12-21 — Google combined audiences on a Display create (#972)

**Update** — `googleAdsConfig.combinedAudiences` (and each `displayAdGroups` entry's) takes existing
`customers/{id}/combinedAudiences/{id}` resource names on the campaign's own account, the ones the
audience lookup lists with `type=combined_audience`, and sends them as `combinedAudience` ad group
criteria on Display, beside the custom audiences. Behind the new `GOOGLE_ADS_COMBINED_AUDIENCES_ENABLED`
(chart default `"false"`), refused in `PreflightCreate` and `Dispatch` while off, and gated on
global_marketing_ops at create. Refused on every other channel; the Display resume counts them
(`display_targeting.go`, `display_adgroups.go`, `display_resume.go`, `internal/dispatch/googleads.go`,
`googleads_preflight.go`, `internal/service/create_marketing_ops.go`).
