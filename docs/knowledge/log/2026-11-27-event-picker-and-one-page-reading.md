# 2026-11-27 — Event picker listing, one reading of an event page, and three audience fixes

**Update** — the campaign-service half of the audience simplification: operators pick an event
from a list instead of pasting its URL, and an audience draft reads the event page once.

- **Upcoming events endpoint.** `GET /projects/{project_id}/audience-builder/events`
  (`list-audience-upcoming-events`) serves the events site's public listing through the new
  `internal/platform/lfevents` package: cached for an hour, served stale through an outage of the
  site, 503 only when nothing is held. It does not go through the explorer's `ready()`, so a
  project with no HubSpot connection can still choose its event.
- **One reading of an event page.** `AudienceExplorer.readEventPage`
  (`internal/dispatch/audience_event_page.go`) is now the single fetch-parse-enrich path behind
  both `eventIdentity` (discovery) and `customEventContext` (interpret), with a 10 minute,
  64 entry cache keyed by the URL. Drafting from an event page used to fetch the page and call
  the model twice, once per endpoint. A reading whose brand extraction failed is returned but
  not kept.
- **The listing beats the markup.** When the page is one of the upcoming events, its listed name,
  dates and place replace the parsed ones. Events-site pages often parse to a browser title and
  no dates, and an event with no dates got no year, so no past editions and no
  current-registrants row (the AGNTCon + MCPCon Japan finding of 2026-10-21).
- **A warehouse outage is not a first-time event.** `CustomEventContext.PastEditionsUnchecked`
  records a failed past-editions lookup; interpret adds a note saying the editions could not be
  checked instead of "no past editions were found".
- **`WithEventYear` sees a joined year.** "Summit2026" no longer becomes "Summit2026 2026".
- **Combined event lists are named for the event.** A custom list holding two or more of past
  registrants, course enrollees and page visitors is `<YYQN> - <Label> - Event Audience`; a
  single-signal list keeps its name.
