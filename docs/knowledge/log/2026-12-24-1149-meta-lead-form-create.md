# 2026-12-24 — Build a Meta Instant Form (#1149)

**Update** — `POST /projects/{project_id}/meta-ads/lead-form-creations` (`create-meta-ads-lead-form`)
builds an Instant Form with Meta `POST /{page_id}/leadgen_forms` on the Page of the connection a Meta
create uses, and returns the id `metaConfig.leadFormId` takes. The form is live at once and can be
archived but never edited or deleted, so every input is checked first and the POST is sent once: an
unclear result is a 503 saying the form may exist.

The connection's credential reads the Page's access token, which is used for that one POST and is never
stored, logged or put in an error. A Page that has not accepted Meta's lead ads terms is refused.
`global_marketing_ops` only, at the gateway (`marketing-ops-write-api`) and in the service. Off behind
`META_LEAD_FORM_CREATE_ENABLED`. From Meta's docs, never run live.
