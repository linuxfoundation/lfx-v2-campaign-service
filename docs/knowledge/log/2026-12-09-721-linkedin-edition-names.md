# 2026-12-09 — LinkedIn group and campaign names per edition

**Fix** — The LinkedIn campaign group was found by `Events | <event> | <project>` and the
campaign by its full name in that group. Neither carried an edition, so an event named
without a year found last year's group and could reuse last year's campaign with its old
bid, budget and settings (#721, LinkedIn gap L3).

- The group name ends with the brief id's first 12 hex characters (the #697 short id),
  so each brief, one per edition, has its own group, and the group-scoped campaign
  lookup never reaches another edition's campaign.
- A year-less event name gets the edition year in the Event segment of both names, from
  the brief's `event_slug` year segment, else `event_details.dates`. The campaign name
  keeps lf-dbt's 8 segments.
- Both come from the stored brief, so a retry composes the same names and finds its own
  group and campaign. Existing groups and campaigns keep their names.
- No fallback lookup of the pre-#721 group name: finding `Events | <event> | <project>`
  is exactly how another edition's group was picked up. A create left partial before the
  deploy (group created, unconfirmed or pending) keeps its claim and answers
  "reconciliation required" instead of dispatching again, so it does not reach the new
  names on its own; reconcile it by hand. lf-dbt stores the campaign group name but does
  not parse it, so the extra segment is safe there.
