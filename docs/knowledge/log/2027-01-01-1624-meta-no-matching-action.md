# 2027-01-01 — No matching Meta action is no data, not 0 (lfx-self-serve#1624)

**Change** — Meta lists no `actions` entry both when nobody converted and when it does not receive the
event, so a missing entry no longer reads as a measured 0.

- **Campaign metrics:** `conversions` is absent. The status is `unavailable`, or `no_conversions` when
  the window also had no clicks.
- **Daily performance:** the day has no `conversions`.
- **Account monitor:** the campaign has no `conversions`.

An entry of `0`, and a window with no delivery, are still a measured zero. The `no_conversions` rule no
longer fires on a Meta campaign with clicks and no such action. `leads` is unchanged.

Concepts updated: `code/internal-platform-meta.md`, `architecture/meta-daily-performance.md`.
