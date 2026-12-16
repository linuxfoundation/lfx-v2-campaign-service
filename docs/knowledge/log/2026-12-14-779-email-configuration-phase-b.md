# 2026-12-14 — Email configuration: natural-language email to an approved HubSpot draft (Phase B)

**Creation** — The briefs service gains a per-brief **email configuration** and five routes under
`/projects/{p}/briefs/{b}/email-config` (get, and POST resolve, validate, approve, stage), stored in the new
`email_configurations` table (migration 000066). A connected model extracts what the operator said
through `cmd/campaign-mcp`; the service resolves the rest deterministically (template, inherited
sender, subscriber or registration lists, mandatory standard suppressions, footer, recorded
schedule) and returns what is still missing as questions with candidates. The mandatory
suppressions are server-set on every resolve and have no input field. Validate runs every check
staging needs without writing HubSpot; approve records the token's actor at an exact version; stage
claims the row, records the audience through attach-existing and starts a `create-campaigns` job
that leaves a HubSpot DRAFT. Nothing is sent or scheduled.

The HubSpot dispatcher writes a configured sender after the send list (STEP 2B; a refused write is a
job warning), and `hubspot.Email.From` is read by `GetEmail` only and never serialised, so no
reply-to address reaches the job result. `cmd/campaign-mcp` gains seven tools (`read_email_guidance`,
`generate_email_copy`, `get_email_configuration`, `resolve_email_configuration`, `validate_email_configuration`,
`approve_email_configuration`, `stage_email_draft`) and an embedded guidance procedure; approve
refuses locally without `confirm: true`. A deleted brief's configuration is scrubbed with its
wizard sessions. Cut from the plan: `create_brief` (the operator creates the brief in LFX One) and
the sender on an A/B variant (A/B stays out of the configuration).
