# 2026-12-31 — Meta targeting read (#1248)

**Update** — `get-campaign-targeting` (`GET …/campaigns/{campaign_id}/targeting`) now serves Meta as well as LinkedIn
and Reddit, through a new `meta_targeting` member: one entry per ad set the create recorded, with the members
`update-campaign-targeting` (#981) writes, Meta's names beside its ids, and why a member cannot be changed
(`not_editable_reasons`) or can only be cleared (`clear_only_reasons`), as the update's own checks say. Read only; the `global_marketing_ops` check stays.
Gated by the update's `META_TARGETING_UPDATE_ENABLED` (default `"false"`); not probed live. See
[internal/dispatch](../code/internal-dispatch.md) and [internal/service](../code/internal-service.md).
