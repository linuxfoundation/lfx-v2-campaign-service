# 2026-12-14 — campaign-mcp: follow-ups from PR #780's last review round (#779)

**Fix** — `attach_audience_lists` gives each blank-entry refusal its own remedy, and a blank
suppression id says never to attach without it (it is an unresolved standard list) instead of
suggesting it may be left out. A confirmed attach is reported as unconfirmed only when the
request was actually written to the connection, which `statusDoer` records from the transport's
own trace (`httptrace` `WroteRequest`); a call cancelled first, a refused dial or a TLS handshake
timeout never sent it and is a plain failure. `parseOrigin` returns a fixed message
rather than the parser's, which quotes the URL and could print a password from user info.
`make run-mcp` keeps stdout for JSON-RPC: the build's output goes to stderr and the recipes are
silent. `find_brief` logs the brief's lifecycle as `brief_status`, not a second `status` key.
