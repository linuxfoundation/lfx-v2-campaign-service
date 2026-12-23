# 2026-12-23 — Display viewable CPM behind a flag (#1104)

**Update** — C27 part 2: a Display create can bid `manual-cpm` (viewable CPM), sent as
`campaign.manualCpm: {}`, with a required `cpmBid` (overridable per `displayAdGroups[].cpmBid`) sent
as each ad group's `cpmBidMicros`, while `GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED` is exactly
`"true"` (default off). Refused off Display, with the flag off, and on the live bid strategy change;
`cpmBid` is refused under any other strategy. The Display resume checks the CPM bid too. Not probed;
the probe is listed on #1104. Concepts updated: `code/internal-platform-googleads.md`,
`code/internal-dispatch.md`, `kubernetes/deployment.md`.
