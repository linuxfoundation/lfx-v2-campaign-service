# 2026-12-23 — #1000 LinkedIn video views objective at create

**Update** — `linkedInConfig.objective` takes `"video_views"` for a video create: objectiveType
`VIDEO_VIEW`, optimizationTargetType `MAX_VIDEO_VIEW`, costType `CPV`, automatic bidding, name
segment `Video Views`. Behind `LINKEDIN_ADS_VIDEO_VIEWS_ENABLED` (off by default). Image, carousel,
text, document and boost creates, a manual bid and `targetAmount` are refused with a 400 before a
job exists. A same-name campaign is reused only when it reports `VIDEO_VIEW` and `MAX_VIDEO_VIEW`.

LinkedIn (li-lms-2026-11) spells the objective `VIDEO_VIEW` everywhere but the schema's
objectiveType list (`VIDEO_VIEWS`); this service sends the singular. Not live-verified: the paused
probe on #1000 checks it and `costType` `CPV` before the flag is turned on.

Tests: `video_views_test.go` (rules, wire fields, refusals before any POST, name reuse) and
`linkedin_video_views_test.go` (gate, video only, a SINGLE_VIDEO create end to end, Dispatch refusal
with no requests).
