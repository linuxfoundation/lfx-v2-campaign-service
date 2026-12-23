# 2026-12-23 — LinkedIn Lead Gen Form create (#1067)

**Update** — `POST /projects/{project_id}/linkedin-ads/lead-form-drafts`
(`create-linkedin-ads-lead-form`) builds a DRAFT Lead Gen Form with LinkedIn `POST /rest/leadForms`
on the account the lead form picker reads, and returns its id and `urn:li:adForm:{id}` for
`linkedInConfig.leadGenForm` (brief item LC12). Every field is checked against LinkedIn's
documented limits before anything is sent (`linkedin.NormalizeLeadFormDraft`), with an https
privacy policy link required. The POST is sent once; an unclear outcome is a 503 saying the form
may exist. The route joins the gateway's `marketing-ops-write-api` rule, and the service checks
`global_marketing_ops` itself, fail closed, through a shared `ConnectionService.requireGlobalMarketingOps`
the audience forecast's segment check now uses too. `cmd/campaign-service` answers the route's
disabled 400 before the body is decoded through `gateCreateRoute`, shared with the Reddit audience
create. Off behind `LINKEDIN_ADS_LEAD_FORM_CREATE_ENABLED`. Not probed live.
