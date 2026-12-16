# 2026-12-14 — Email configuration: PR #778 second review round (#779)

**Fix** — Stage binds the campaign job to the audience row its attach recorded:
`hubspotConfig.expectedAudienceId` / `expectedAudienceVersion` make dispatch refuse, before any
HubSpot write, when the brief's newest audience is another row, so recipients cannot change between
approval and the job; stage refuses when attach returns no record. The claim clears an earlier
stage's job id, so resolve's "stage in progress" guard sees a new stage. Several lists with the same
exact name are a question, not the first one, for named lists and the registrants list. The body
check matches dispatch: a newsletter body must pass `hubspot.HasNewsletterContent`, and an event
body needs visible text.
