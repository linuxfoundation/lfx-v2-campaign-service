# 2026-12-14 — campaign-mcp: PR #780 first review round (#779)

**Fix** — The recorded HTTP status is reset before each request, and an untyped error that a
deadline, cancellation, network error or truncated body explains is a transport failure even when
headers arrived, so a later request's lost answer is never reported as the earlier request's 200
that "could not be decoded". `get_event_registrants` reports absence only when the service says
`will_create` (an empty id otherwise means HubSpot's search failed, and says so), and a failed
count keeps the list it found. `attach_audience_lists` refuses a blank id in any list argument
instead of dropping it (a blank suppression id is an unresolved standard list), gets the whole
timeout ceiling because its work grows with the editions it names, and reports a timeout as
unconfirmed and safe to retry. Docs: the timeout maximum and the destructive annotation in
`cmd-campaign-mcp.md`, and the catalog's list-creation sentence.
