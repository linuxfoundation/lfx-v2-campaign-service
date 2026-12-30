# 2026-12-30 — The event's suppression row no longer takes a sibling event's list

**Fix** — `suppression-lists` offered, under "This event" and ticked by default, the OpenSSF
"26Q2 - OpenSSF: European Open Source Security Forum - Last Chance Suppression List" (73 contacts)
for the ASWF "Open Source Forum": `MatchesEventSuppression` accepted any ONE word shared with the
event, and that name shares three. Seen live on tlf while walking the event-email flow.

- `MatchesEventSuppression` now requires that every word of the name that says which event the
  list is for is the event's (`namesOnlyTheEvent`), with the suppression wording
  (`eventSuppressionNoise`), quarter codes and years set aside, so an earlier edition's list and the
  family's "KubeCon - LF Events Suppression List" are still found, and a sibling event's list, which
  always carries a word the event does not have, is not.
- `MatchesBrandEventSuppression` is the form `brandAndEventRows` (`internal/dispatch`) uses: the
  brand's words are allowed beside the event's, for the "<quarter> - <brand> - <event>" convention,
  but never stand in for them, so the brand's opt-out list keeps to its own row.
- `TestMatchesEventSuppression_RejectsASiblingEventsList` pins the live case and the kept ones.

Concepts updated: `code/internal-audience.md`.
