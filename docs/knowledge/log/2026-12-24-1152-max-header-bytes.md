# 2026-12-24 — Limit the size of request headers (#1152)

**Update** — The HTTP server now sets `MaxHeaderBytes` to `MaxRequestHeaderBytes` (64 KiB). Before, net/http's
default of 1 MiB per request applied, read before authentication and outside the body caps. A larger
request gets a `431` from net/http and reaches no handler. See
[pkg/constants](../code/pkg-constants.md) and [cmd/campaign-service](../code/cmd-campaign-service.md).
