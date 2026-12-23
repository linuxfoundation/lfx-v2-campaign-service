# 2026-12-23 — LinkedIn: add or replace a creative on a live campaign (#1035)

**Update** — A new lever, `add-linkedin-creative` (`POST …/campaigns/{id}/linkedin-creatives`), adds
ONE creative to a LinkedIn campaign this service created (brief item LC2): a dark post and a DRAFT
creative built with the create's own helpers, matching the campaign's format (single image / article,
or video; text, carousel, document and boost campaigns are refused), with `activate` to send one
ACTIVE write and `replaces_creative_id` to pause another creative through
`toggle-linkedin-creative-status` once the new one is confirmed ACTIVE. Every write is sent once; an
unclear outcome is UNCONFIRMED and names what exists. The campaign read now carries `type` and
`format`. Gated by the new `LINKEDIN_ADS_CREATIVE_ADD_ENABLED` (default `"false"`). Not probed live.
