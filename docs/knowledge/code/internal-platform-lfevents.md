---
type: "Code Concept"
title: "internal/platform/lfevents"
description: "Reads the Linux Foundation's public upcoming-events listing through the guarded client, caches it for an hour, serves the last copy when the site fails, and matches an event page to its listing row."
resource: "internal/platform/lfevents"
---

# internal/platform/lfevents

Reads the events site's own JSON listing
(`https://events.linuxfoundation.org/wp-json/lfevents/v1/events?status=upcoming`) so an operator
can pick an event by name instead of pasting its page URL. The address is a constant of the
package: no caller supplies a URL, so the only outbound risk is the one the guarded client
(`eventurl.NewGuardedClient`, with the deployment's NAT64 prefixes) already closes.

## What it keeps

`Catalogue.Upcoming` returns the events soonest first, each with the site's id, name, page URL,
ISO start and end dates, city, country and the virtual flag. Names and places are HTML-unescaped
(the listing is WordPress output) and every string is bounded. A row with no name or no http(s)
page address is dropped. The listing carries no brand or project, so none is exposed.

## Cache and failure

- One read is served for an hour (`cacheTTL`); the site's CDN caches the listing for five.
- `Upcoming` re-judges "ended" on every read, against the calendar date twelve hours behind UTC,
  the last place still in a given day: an event's dates are local days with no zone, so its last
  day is dropped only once it has ended everywhere, not at midnight UTC (which fell in the
  afternoon of an event's last day in the Americas).
- Concurrent callers share one read. The read belongs to the catalogue, not to the caller that
  started it: it runs detached from that caller's cancellation, bounded by `fetchTimeout`, and
  every caller, the first included, waits on the shared outcome under its own context. A caller
  that gives up stops only its own wait. This matters because the explorer's page lookup allows
  four seconds while the picker allows a full read, so a lookup timing out must not fail a
  picker request waiting on the same read.
- When a re-read fails and an earlier copy is held, that copy is served with `stale = true`.
  With nothing held the answer is `ErrUnavailable`, whose text never includes the response body
  or the address.
- After a failed read the held copy is served stale for `retryInterval` (one minute) without
  reaching the site again. Otherwise every request during an outage would start its own read,
  each waiting out `fetchTimeout` while holding a copy it could serve at once, and a fast failure
  would be retried at request rate. With nothing held (a failed first read after a restart) the
  same interval applies: the saved cause is returned as `ErrUnavailable` without a new read. A
  successful read clears it.
- "Upcoming" is re-judged on every read: an event whose last day has passed is dropped from a
  held copy, so a stale listing does not offer finished events.

## Matching a page

`Match` (cache only) and `Lookup` (reads the listing first if none is held) find the event whose
page is a given URL, comparing host and path and ignoring scheme, `www.`, case, a trailing
slash, query and fragment. An event that has ended since the read is no match, as `Upcoming`
would not list it: an events site reuses one page for every edition, and a held copy's past
dates must not replace the page's newer ones. `internal/dispatch` uses `Lookup` in `readEventPage` to take the
listing's name, dates and place in preference to the page's markup.

## Wiring

`Container.eventCatalogue` builds one catalogue per process and hands the same instance to the
audience-builder service (the `GET .../audience-builder/events` endpoint) and to the audience
explorer.
