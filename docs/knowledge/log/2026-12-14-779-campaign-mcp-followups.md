# 2026-12-14 — campaign-mcp: follow-ups from PR #780's last review round (#779)

**Fix** — `attach_audience_lists` gives each blank-entry refusal its own remedy, and a blank
suppression id says never to attach without it (it is an unresolved standard list) instead of
suggesting it may be left out. A confirmed attach is reported as unconfirmed only when the
request was sent (a timeout, a dropped connection or a cancellation); a refused dial never
reached the service and is a plain failure (`neverSent`). `parseOrigin` returns a fixed message
rather than the parser's, which quotes the URL and could print a password from user info.
`make run-mcp` keeps stdout for JSON-RPC: the build's output goes to stderr and the recipes are
silent. `find_brief` logs the brief's lifecycle as `brief_status`, not a second `status` key.
