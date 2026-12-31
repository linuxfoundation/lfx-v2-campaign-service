# 2026-12-31 — The event's own unsubscribed and bounced lists stay on its suppression row

**Fix** — The identity check added on 2026-12-30 (`namesOnlyTheEvent`) kept its own hand-written
vocabulary of suppression wording (`eventSuppressionNoise`), narrower than the one
`hasGenericSuppressionHint` recognises, so an event's own "KubeCon - Unsubscribed Contacts" or
"KubeCon - Bounced Contacts" was recognised as a suppression and then refused as not the event's,
over "bounced" and "contacts", and `OptionalSuppressionLists` returned no event row for it. Found
by the pre-PR review of the email-flow branch and proven first by a focused test against the
unchanged code.

- `isEventSuppressionNoise` derives the suppression wording from `suppressionNameHints`, the
  source `hasGenericSuppressionHint` reads: a word carrying a hint ("suppressions",
  "unsubscribed", "bounced") or a word of a multiword hint ("do not email", "opt out") is noise.
  `eventSuppressionNoise` keeps only the list-kind words and the portfolio's labels, with
  "contact"/"contacts" added.
- A sibling event's list is still refused, because its extra word is the sibling's name:
  `TestMatchesEventSuppression_RejectsASiblingEventsList` is unchanged, and
  `TestMatchesEventSuppression_KeepsTheEventsOwnListKindLists` pins the kept lists.

Concepts updated: `code/internal-audience.md`.
