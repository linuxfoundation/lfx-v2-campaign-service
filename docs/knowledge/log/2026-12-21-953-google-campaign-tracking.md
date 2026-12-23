# 2026-12-21 — Google campaign tracking template, final URL suffix and custom parameters at create (G34, #953)

**Update** — `googleAdsConfig.trackingUrlTemplate`, `finalUrlSuffix` and `urlCustomParameters` are
set on the campaign at create on every channel, behind the new `GOOGLE_ADS_TRACKING_ENABLED`
(chart default `"false"`). The client's preflight (`validateURLTracking`) refuses a template
without a final-URL tag or with a bad start, a malformed suffix, whitespace, over-long text, more
than 8 custom parameters, a malformed or reserved (`utmcampaign`) key or a value with whitespace,
`&`, `=`, `?` or `#`, a template that does not start with a final-URL tag or https://, and any
template or suffix that sets one of the utm_ keys LFX puts on every final URL; the automatic UTMs are unchanged.
It also refuses `{unescapedlpurl}` in a template or custom parameter value, userinfo or an empty
host in an https:// template, a custom parameter value over 200 bytes (the Google Ads API limit), a final-URL tag or `{ignore}` in a suffix, and invalid UTF-8 in any of them;
config_snapshot keeps the suffix as its parameter count only. A Display resume with
tracking set is refused (`tracking.go`, `display_resume.go`, `internal/dispatch/googleads.go`).
