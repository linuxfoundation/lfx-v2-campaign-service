# 2026-12-23 — Meta targeting update (#981)

**Update** — `update-campaign-targeting` (`PATCH …/campaigns/{campaign_id}/targeting`) now serves Meta as well as
LinkedIn and Reddit, through a new `meta_targeting` member: ages, genders, custom audiences, Advantage+ audience,
languages, interests, behaviors, work positions, countries, regions and cities. A named member replaces, an absent one
is left alone, an empty list clears. Meta replaces an ad set's whole targeting on every update, so the service reads it,
merges, and sends every other member back as read; targeting it cannot merge safely (narrowed detailed targeting,
postal codes or a radius when locations are named) is a 409. The create's flags, rules and lookups apply to each member. Placements,
devices and operating systems are not editable, and there is no Meta targeting read yet. Gated by the new
`META_TARGETING_UPDATE_ENABLED` (default `"false"`); not probed live. See
[internal/dispatch](../code/internal-dispatch.md) and [internal/platform/meta](../code/internal-platform-meta.md).
