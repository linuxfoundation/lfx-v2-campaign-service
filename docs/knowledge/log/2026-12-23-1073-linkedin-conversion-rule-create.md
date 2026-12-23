# 2026-12-23 — LinkedIn conversion rule create (#1073)

**Update** — `POST /projects/{project_id}/linkedin-ads/conversion-rules`
(`create-linkedin-ads-conversion-rule`) creates an Insight Tag conversion rule with LinkedIn
`POST /rest/conversions` on the account the conversion picker reads, and returns its id and
`urn:lla:llaPartnerConversion:{id}` for `linkedInConfig.conversions` (brief item LC13). The type,
attribution type, 1/7/30-day windows, value against `value_type` and the account's currency (read
first), and URL rules are checked before anything is sent (`linkedin.NormalizeConversionRuleDraft`).
The POST is sent once; an unclear outcome is a 503 saying the rule may exist. The route joins the
gateway's `marketing-ops-write-api` rule, the service checks `global_marketing_ops` itself, and
`gateCreateRoute` answers the disabled 400 before the body is decoded. Inside the gate, this route
and the lead form create (#1067) refuse, through `refuseMalformedAccountQuery`, an `account_id` the
decoder would read as omitted (an invalid escape or an empty value), so neither writes on the
default account instead of the one named. Off behind
`LINKEDIN_ADS_CONVERSION_CREATE_ENABLED`. The token's scope (the docs list `rw_ads`; the brief cited
`rw_conversions`) must be verified before it is turned on. Not probed live.
