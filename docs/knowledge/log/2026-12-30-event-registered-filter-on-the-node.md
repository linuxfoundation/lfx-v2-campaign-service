# 2026-12-30 — Past-edition registrants are matched on the `UNIFIED_EVENTS` node itself

**Fix** — `registeredForEvent`, the qualifier groups 5 and 7 of the standard plan use for "has
registered for this past edition", nested an AND branch under the `UNIFIED_EVENTS` node to hold
the `event_name` equality. HubSpot's list API refuses that shape; `CurrentRegistrantsFilter` had
already moved to the custom builder's live-verified one (`eventWith`, filters on the node itself)
and left the standard plan's filter behind, noted as unfixed since the event-picker work.

- `registeredForEvent` is now `eventWith(registrationEventTypeID, event_name IS_EQUAL_TO name)`:
  the exact-name match is kept, the nesting is gone. Still never a sibling property filter, which
  would test a contact property that does not exist and match nobody.
- `TestEventRegisteredFilter_PutsNameOnTheUnifiedEventsNode` replaces the test that pinned the
  nested shape; the region filter test needed no change.

Concepts updated: `code/internal-audience.md`.
