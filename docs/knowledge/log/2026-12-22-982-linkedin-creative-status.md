# 2026-12-22 — LinkedIn: pause or resume one creative (#982)

**Update** — A new lever, `toggle-linkedin-creative-status`
(`POST …/campaigns/{id}/linkedin-creatives/{creative_id}/status`), pauses or resumes ONE creative of
a LinkedIn campaign (brief item LC1). It reads the creative first (it must be under this campaign),
sends one `intendedStatus` PARTIAL_UPDATE, and answers LinkedIn's in-review 400 with a clear 409. A
deliberate pause is recorded on the campaign row (`userPausedCreativeIds`) under the Reddit and Meta
levers' record rules, and `toggle-campaign-status` ACTIVE now leaves those creatives paused after
reading LinkedIn to prove it (ACTIVE there, another campaign, or every creative held is 409;
unreadable 503; nothing written). Gated by the new `LINKEDIN_ADS_CREATIVE_STATUS_ENABLED` (default
`"false"`). Not probed live.
