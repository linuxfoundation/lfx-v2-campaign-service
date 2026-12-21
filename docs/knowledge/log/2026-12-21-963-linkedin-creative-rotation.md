# 2026-12-21 — #963 LinkedIn creative rotation at create

**Update** — `linkedInConfig` takes an optional `creativeSelection`, `OPTIMIZED` or `ROUND_ROBIN`,
sent as the campaign's field of the same name, behind `LINKEDIN_ADS_CREATIVE_ROTATION_ENABLED`
(off by default). Omitted, the create body is unchanged: no `creativeSelection`, so LinkedIn
applies its default (`OPTIMIZED`). With the flag off, a create naming one is a 400 before a job
exists; so is a non-string value or any other value. A campaign reused by name keeps its own
rotation, and the result gets a warning step.

LinkedIn (li-lms-2026-11, Create and Manage Campaigns) refuses `OPTIMIZED` only on Message and
Conversation Ads (`SPONSORED_INMAILS`) and Connected TV campaigns. This service creates only
`SPONSORED_UPDATES` and `TEXT_AD` campaigns, so no format or objective is refused.

Not live-verified: neither value has been sent to a live account yet.

Tests: `creative_rotation_test.go` (value rule, body, refusal before any request, reuse warning)
and `linkedin_creative_rotation_test.go` (gate, shapes, Dispatch refusal with no requests, body
end to end).
