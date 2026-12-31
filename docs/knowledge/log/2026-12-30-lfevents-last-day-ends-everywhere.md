# 2026-12-30 — An event stays listed until its last day has ended everywhere

**Fix** — `lfevents.Catalogue` judged "ended" against the date in UTC, so an event whose last day
was still running in the Americas dropped out of the picker (and out of `Match`) from mid-afternoon
on that day; an operator staging a last-day reminder found the event gone. One of the event-picker
review round's open findings.

- `today` is now the calendar date twelve hours behind UTC, the last place on Earth still in a
  given day, so an event's last local day is over everywhere before the event is dropped.
- `TestUpcoming_KeepsAnEventUntilItsLastDayHasEndedEverywhere` pins the boundary a minute either
  side; the test clock gained `set`.

Concepts updated: `code/internal-platform-lfevents.md`.
