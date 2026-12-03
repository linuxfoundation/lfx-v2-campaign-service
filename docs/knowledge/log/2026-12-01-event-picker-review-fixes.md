# 2026-12-01 — Event picker: gateway route, shared-read ownership and retry backoff

**Fix** — findings from the local pre-PR review of the upcoming-events listing.

- **The endpoint is now routed.** `GET /projects/{project_id}/audience-builder/events` was served
  by the binary but missing from the chart's HTTPRoute regex and the Heimdall RuleSet, so a
  deployed request never reached it. `events` is added to both, with a positive row and a
  rejected `events/anything` row in `parity_test.go`.
- **The shared read belongs to the catalogue.** `lfevents.Catalogue` ran its one coalesced read
  under the context of whichever caller arrived first, so that caller disconnecting or timing out
  failed every caller waiting on the same read. The read now runs detached, bounded by
  `fetchTimeout`, and every caller waits on it under its own context.
- **A failed read is not retried on every request.** After a failed read a held copy is served
  stale for `retryInterval` (one minute) before the site is tried again.
- **The late bindings are pinned.** Two wiring tests in `internal/container` drive the events
  endpoint and the explorer through the container's own constructors, so deleting either
  `SetEventCatalogue` call fails a test. The catalogue's concurrency tests wait on an explicit
  signal rather than a sleep, and bound every wait.
- **Concepts caught up.** `design`, `internal/service`, `internal/dispatch` and `internal/audience`
  now describe the endpoint, the one-reading path and the combined-event list name.
