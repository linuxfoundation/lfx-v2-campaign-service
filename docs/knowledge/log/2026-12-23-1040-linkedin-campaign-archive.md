# 2026-12-23 — LinkedIn: archive a campaign from LFX (#1040)

**Update** — A new lever, `archive-linkedin-campaign` (`POST …/campaigns/{id}/linkedin-archive`), sets
a LinkedIn campaign this service created to ARCHIVED (brief item LC4, archive only; rename and
duplicate are listed on the issue for probes). It reads the campaign first, refuses an ACTIVE one
(pause it first) and a terminal one, sends nothing when it is ARCHIVED already, sends the one write
once and reports an unclear outcome as UNCONFIRMED. The row's Result records `linkedInArchivedAt`.
Gated by the new `LINKEDIN_ADS_CAMPAIGN_ARCHIVE_ENABLED` (default `"false"`). Not probed live.
