# 2026-12-03 — Events catalogue, event-page reading, registrants lists and master lookup review fixes

**Fix** — review findings on the events picker and per-edition registrants lists (PR #702).

- **Catalogue retry without a copy** (`lfevents.Catalogue.Upcoming`). After a failed first read
  `retryAfter` was honoured only when a copy was held, so an outage after a restart retried the
  events site at request rate. With nothing held the saved cause is now returned as
  `ErrUnavailable` until the interval passes.
- **Match skips ended events** (`lfevents.Catalogue.Match`). It searched the unfiltered cache, so
  during an outage a reused event-page URL could still match last edition's row and overwrite the
  page's newer dates. It now applies `Upcoming`'s expiry rule.
- **A timed-out lookup is not cached** (`readEventPage`). A catalogue lookup that ran out of time
  left a dateless reading cached for ten minutes after the listing had loaded. `lookUpEvent` now
  reports whether its answer is settled, and only a settled reading is stored.
- **One reading for concurrent callers** (`readEventPage`). The draft and its opt-in discovery
  start together; they now share one fetch and one model call through a singleflight keyed by URL.
- **The confirming read is checked** (`verifyRegistrantsList`). The read after rewriting a legacy
  registrants filter is validated like the first read: another edition or a non-reusable list is a
  `StandingListConflictError`, and a rewrite undone on every write fails after
  `standingGrowAttempts` writes.
- **The edition round-trips** (`RegistrantsListMatches`). "KubeCon NA  2026" (two spaces, or a tab)
  is written as "KubeCon NA" + "2026" and read back as "KubeCon NA 2026", so the service refused its
  own list with a 409. The rebuilt spelling is accepted beside the requested one; the stored values
  are still pinned exactly.
- **CONTAINS is evidence, not exclusive membership** (`RegistrationEvidence`). A name-and-year
  contains also selects co-located events recorded under one combined `event_name`, so QA no
  longer sets the list's display name aside for it. `RegistrantsListMatches` keeps its own exact
  reading.
- **Masters under today's name are found again** (`ExistingMasterProbes`, `MatchesExistingMaster`).
  A default master is named `<YYQN> - <brand> - <event>` with no "Master" tag; the lookup now also
  probes `<brand> - <event>` and `<event>` and recognises that exact shape (any quarter, years set
  aside, an optional selection fingerprint), while ordinary lists with another segment stay out.
- **MegaLinter**: `gorilla/websocket` bumped for GO-2026-6278 (osv-scanner), and a path-and-value
  gitleaks allowlist for the `linkedInConfig` key in `bidding.go` (betterleaks). Both failed on
  `main` too.

See [internal/dispatch](../code/internal-dispatch.md),
[internal/platform/lfevents](../code/internal-platform-lfevents.md) and
[MegaLinter and secret scanning](../architecture/megalinter-secrets.md).
