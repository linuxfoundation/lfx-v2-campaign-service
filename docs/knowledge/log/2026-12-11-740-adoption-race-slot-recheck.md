# 2026-12-11 — A create's claim rechecks its slot so an adoption cannot race it

**Fix** — a create that claims a version past every used one (a `new_version` past a complete
campaign, a replacement after a campaign removed upstream was retired, or a plain create on a slot
whose campaigns were all deleted) checked only its own target version under the slot lock. An
adopt that bound slot 1 between the create's slot read and its claim conflicted with nothing, so
both succeeded and the slot held two live campaigns (#740, raised by Copilot on #739).

- `GetCampaignByPlatformWithMaxSlotVersion` also returns the ids of every live campaign on the
  slot, from the same statement.
- `ClaimNewCampaignVersion` takes them as a `domain.SlotSeen`. Under the slot lock it refuses
  with `domain.ErrSlotChangedSinceRead` when a live row at another version is not among them,
  writes nothing, and hands that row back. A seen campaign deleted since the read refuses
  nothing, so a slot with several live campaigns is not refused for its older ones.
- The orchestrator sets the expectation on those three paths only. It reuses a complete unseen
  campaign (an adopt) and reports an unfinished one as still being created, or as needing
  reconciliation when it recorded something upstream.

Concepts updated: `code/internal-service.md`, `code/internal-infrastructure-postgres.md`. Tests:
`internal/infrastructure/postgres/dbtest/slot_version_live_test.go`,
`internal/service/orchestrator_upstream_gone_test.go`.
