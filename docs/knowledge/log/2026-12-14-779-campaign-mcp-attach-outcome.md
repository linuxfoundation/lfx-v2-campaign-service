# 2026-12-14 — campaign-mcp: an unanswered attach is unconfirmed, never "unsent" (#779)

**Fix** — Supersedes the request-written tracking added in PR #782 (`statusDoer`'s `httptrace`
`WroteRequest` flag), which raced with the transport's write goroutine and could not see a write
that failed partway. Any transport failure on a confirmed `attach_audience_lists` is now reported
as unconfirmed: it may or may not have been recorded, and the attach is safe to repeat. Whether the
request reached the service is never claimed either way. `TestAttachTransportFailuresAreUnconfirmed`
covers a refused connection, a call cancelled first and a timeout after sending; the package runs
clean under `go test -race`.
