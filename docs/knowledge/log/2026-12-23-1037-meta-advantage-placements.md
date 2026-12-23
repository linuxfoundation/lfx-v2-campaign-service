# 2026-12-23 — #1037 Meta Advantage+ placements

**Creation** — `metaConfig.advantagePlacements: true` sends the ad set without placement fields, so Meta
chooses among all of its placements. Refused beside a `placements` entry. Behind
`META_ADVANTAGE_PLACEMENTS_ENABLED` (default off). Without it the request is unchanged.

Source: Meta's Placement Targeting reference. Not verified against a live ad account.
