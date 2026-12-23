# 2026-12-22 — #983 LinkedIn brand awareness objective at create

**Update** — `linkedInConfig.objective` takes `"brand_awareness"` with a required
`linkedInConfig.awarenessGoal`, `"reach"` (`MAX_REACH`) or `"impressions"` (`MAX_IMPRESSION`):
objectiveType `BRAND_AWARENESS`, costType CPM, automatic bidding, name segment `Awareness`. Behind
`LINKEDIN_ADS_BRAND_AWARENESS_ENABLED` (off by default). Image and video take either goal, carousel
impressions only; text, document, boost, a manual bid and `targetAmount` are refused with a 400
before a job exists, as is a goal with another objective. A same-name campaign is reused only when
it reports `BRAND_AWARENESS` and the same goal.

LinkedIn (li-lms-2026-11) spells the impressions goal `MAX_IMPRESSION` in both API enum tables and
`MAX_IMPRESSIONS` only in the Campaign Objectives UI mapping; this service sends the singular.

Not live-verified: the paused probe on #983 checks `MAX_IMPRESSION` and `MAX_REACH` under
`BRAND_AWARENESS` before the flag is turned on. The frequency cap is a separate follow-up.

Tests: `brand_awareness_test.go` (rules, body per goal, refusals before any POST, name reuse) and
`linkedin_brand_awareness_test.go` (gate, shapes, Dispatch refusal with no requests); the objective
wire test covers both goals end to end.
