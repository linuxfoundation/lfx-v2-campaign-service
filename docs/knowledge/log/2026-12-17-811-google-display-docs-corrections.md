# 2026-12-17 — googleads: corrections to stale Display notes (#811)

**Docs** — corrections to earlier entries, which are left as written:

- `2026-10-06-lfxv2-2665-google-display.md` says the Display ad group is created ENABLED. It has
  been created PAUSED since #535 (`2026-11-06-535-google-ad-groups-created-paused.md`), like
  every channel's.
- The same entry says the landscape and square marketing images are RECIPROCAL, as on Demand
  Gen. `ResponsiveDisplayAdInfo` requires at least one of EACH, and `validateDisplayCreative`
  refuses a creative missing either (#437,
  `2026-11-01-437-google-creative-requests-v23-refuses.md`).
- The same entry allows 5 logos per array. Google caps the landscape and square logo arrays at
  5 COMBINED (`maxDisplayLogos`), which is what the client enforces.
- The same entry, and the `internal/platform/googleads` concept description until now, say
  Display's five automated bidding strategies are not live-verified. A validateOnly probe on
  2026-11-11 verified them (#578, `2026-11-13-578-display-standalone-target-cpa.md`); a target
  CPA is sent as the standalone `targetCpa`. The concept description and its index bullet are
  corrected.
- `2026-12-12-766-google-ad-group-theme-names.md` gives the legacy named Display ad group as
  `<event> - Display | <label>`. Display's is `<event> - Display Network | <label>`; the
  `- Display |` form was Demand Gen's until #781, and is `- Demand Gen |` since.
