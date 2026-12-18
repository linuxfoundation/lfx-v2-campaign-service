# 2026-12-17 — LinkedIn Engagement for image, video and carousel; permanent-only locations (#836, #837)

**Update** — LinkedIn creates take `linkedInConfig.objective: "engagement"` for image, video and
carousel ads (#836): `ENGAGEMENT` / `MAX_CLICK` / `CPM`, automatic only, name segment
`Engagement`; a manual bid, `targetAmount`, text and boost are refused, and document creates are
unchanged (`MAX_REACH`). They also take `linkedInConfig.locationFacet` (#837): `locations` (the
default, recent or permanent) or `profileLocations` (permanent only), sent as the one geo clause;
a permanent-only create records the facet in the result blob so the targeting update keeps it, and
a campaign found by name stops for reconciliation. See
`architecture/linkedin-engagement-and-locations.md`.
