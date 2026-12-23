# 2026-12-23 — LinkedIn query tunnel for long GETs (#985)

**Fix** — PR review of cs#992 (Copilot). A forecast within the local limits (100 geos plus 100
skills) built a query string over LinkedIn's 4 KB limit, which LinkedIn answers with 414, so
valid targeting came back as a 503. `doRequest` now sends any GET whose query string is over
`maxQueryStringBytes` (4000) as LinkedIn's documented query tunnel: a POST with
`X-HTTP-Method-Override: GET`, a form content type and the query string as the body. Retries and
send-once still follow the GET. See
[internal/platform/linkedin](../code/internal-platform-linkedin.md).
