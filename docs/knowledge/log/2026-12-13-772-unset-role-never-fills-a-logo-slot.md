# 2026-12-13 — An asset with no role never fills a logo slot (#772)

**Update** — `SlotSpec.admitsRole` (`internal/creative/slot.go`) now admits a logo slot only for a
`RoleLogo` asset. An unset (or unrecognised) role is still placed by shape in every other slot.
Before, an unset asset counted for both, so a square photo stored before roles existed (#716)
made the Demand Gen and Performance Max logo rows look covered. Self-serve's "Use suggested
images" fills a logo only from a logo-role asset, so Create still asked for a logo the coverage
row said was there (11 Dec sweep, F12).

Only Google publishes logo slots (`googleads/slot_catalog.go`), so no other platform's plan moves.
A library whose logo predates roles now shows the logo as a gap with its requirement. The
operator re-uploads the same bytes with `role: logo`, which fills the unset role without a new
row (#716).

Tests: `TestClassify` role rows (unset and unknown roles fill an ad-image slot, never a logo slot),
`TestGetAssetPlan_RoleReachesThePlan` (unset → ad-image slots only) and
`TestGetAssetPlan_CompleteLibraryHasNoGaps` (its logos carry the logo role). Read only: no write
path, schema or dispatch change. The `role` descriptions in `design/brief.go` say the new rule.
