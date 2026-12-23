# 2026-12-21 — Google content suitability at create (G15, #966)

**Update** — `googleAdsConfig.excludedContentLabels` (Google ContentLabelType names such as
`SEXUALLY_SUGGESTIVE`, `TRAGEDY`, `SOCIAL_ISSUES`, `VIDEO_RATING_DV_MA`) is sent as negative
`CONTENT_LABEL` campaign criteria on Display and Demand Gen, in the campaign's targeting criteria
mutate, behind the new `GOOGLE_ADS_CONTENT_SUITABILITY_ENABLED` (chart default `"false"`). The
client's preflight refuses it on every other channel (Performance Max and Video included) and for
any other label; the Display resume counts the labels with the other campaign criteria
(`content_labels.go`, `campaign_criteria.go`, `display_resume.go`, `internal/dispatch/googleads.go`).
