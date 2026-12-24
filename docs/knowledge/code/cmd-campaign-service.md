---
type: "Go Package"
title: "cmd/campaign-service"
description: "The LFX V2 Campaign Service."
resource: "cmd/campaign-service"
---

# cmd/campaign-service

The LFX V2 Campaign Service. `server.go` builds the HTTP server and mounts each
wired Goa service's handlers — the health/campaign, connection, brief, and
audience servers (`buildMux`). Every service the container wires must also be
mounted here: a service constructed in the container but not mounted is
unreachable (its routes 404) even though the code compiles, which is the bug the
connection-routes change originally fixed. `buildMux` also mounts `GET /metrics` (the Prometheus text exposition format)
directly on the muxer rather than through a Goa method, which is what keeps it out
of the published OpenAPI documents BY CONSTRUCTION rather than by remembering the
`Meta("swagger:generate", "false")` annotation `/livez` and `/readyz` rely on. It is
unauthenticated for the same reason those are — the scraper carries no bearer token —
and is likewise absent from the chart's HTTPRoute and RuleSet, so it is reachable only
in-cluster. See [internal/infrastructure/metrics](internal-infrastructure-metrics.md).

Goa's HTTP transport brings in `github.com/go-chi/chi/v5` indirectly. The
service pins chi to v5.4.0 or later to address GHSA-j6qf-3m9c-vwj3
(CVE-2026-114437); none of this service's Go code installs the affected
`ClientIPFromXFF` middleware, so the specific client-IP spoofing preconditions
are not present in the service's own handler chain.

`debug.LogPayloads()` is intentionally not applied to any
service: payloads carry bearer tokens and (for connections) plaintext provider
credentials, so DEBUG payload logging would leak secrets. `debug.HTTP()` is
still applied, but in clue v1.2.1 it does not log headers or statuses — it only
propagates the runtime `/debug` toggle into the request context (activating
debug-level logs elsewhere); it decodes no payload.

The binary is not only the HTTP server. `bootstrap-system-account` is a SUBCOMMAND of this same
binary that installs or rotates the LF-owned system credentials — the paid-ads accounts and the
shared HubSpot portal (see [internal/bootstrap](internal-bootstrap.md)) — and exits — it mounts nothing and serves nothing. It
lives here rather than in its own `cmd/` because ko publishes the images this repo ships, and a
second binary would need its own publish entry; a subcommand of an already-published image is
runnable as a Kubernetes Job on day one. It reads the same `PG*` configuration as the server for
the same reason: `DATABASE_URL` is not what the chart injects, so a command composing its DSN any
other way is dead in-cluster.

An UNRECOGNISED first argument is refused with exit 2 rather than ignored (`runCommand`). Matching
only the exact subcommand name and falling through meant a typo started the HTTP server instead:
`flag.Parse` stops at the first positional argument, so `bootstrap-system-acount` parsed cleanly and
the Kubernetes Job meant to install credentials came up as a second, healthy, idle replica — nothing
installed, nothing logged, and no exit code for the Job to fail on. Only the FIRST argument is
classified, and only when it does not begin with `-`: a subcommand has to come first, and scanning
further would mistake a flag VALUE (`-p 8080`) for a command and break ordinary startup.

`buildHandler` is the chain seam beside `buildMux`, and exists for the same reason: it
wraps the mounted mux in the service's middleware — innermost `middleware.MaxBodyBytesPerRoute`
(the inbound body cap that answers `413`: `constants.MaxRequestBodyBytes` for the creative-asset
upload, `constants.MaxNonUploadRequestBodyBytes` for every other route, #177), then
`middleware.UploadAdmission`, then request-ID, then debug/OTel, with the in-flight tracker
outermost.

The admission layer's position is security-relevant, which is why it is named here rather
than left to the code. It sits OUTSIDE `MaxBodyBytes` and outside the mux because Goa's
generated handler decodes the request body BEFORE the endpoint authenticates it: the
permit has to be taken while the pre-auth allocation is still ahead of the chain, not after
the decoder has already made it. Inside the body wrapper — or inside the service method —
it would bound only the decode tail and leave the unauthenticated read unguarded while
appearing to bound it. `MaxBodyBytes` bounds ONE body; admission bounds how many may be in
flight at once.

`buildServer` is the third seam, holding the `http.Server` timeouts and the request header cap
(`MaxRequestHeaderBytes`, #1152). The timeouts share one clock:
the write deadline is installed when the headers are read and keeps expiring through the
body read and the handler, so `DefaultReadTimeout` plus `UploadHandlerHeadroom` must stay
within `DefaultWriteTimeout`. Extracting the constructor is what lets a test assert that on
the real object instead of restating the constants. net/http enforces the header cap before the
chain runs, so its `431` has no request id and no trace.

The body cap (`MaxBodyBytesPerRoute`) sits inside the
other wrappers so a refused request still carries a request id and is still traced, but
outside the mux, because the Goa decoders behind the mux are what would otherwise buffer an
unbounded body. Extracting it lets a test drive the REAL chain — a security control's
presence is invisible to any test that exercises the mux directly. See
[internal/middleware](internal-middleware.md) for the cap's rationale and sizing.

## Decoder validation errors do not echo the rejected value (LFXV2-2665)

Every generated server `buildMux` mounts is built with `nonEchoingResponseEncoder`
(`error_formatter.go`) and a **nil** formatter. Goa's generated decoder applies a method's
Pattern/MaxLength/Enum/range/format rules BEFORE the service method runs, and Goa's default error
response (`goahttp.NewErrorResponse`) puts the rejected value into the 400's message
(`... but got value "..."`). A method's own fixed, non-echoing 400 — `platformCampaignIDRule` on
the campaign-ref lookups, for one — is therefore never reached for those inputs, and the raw input
came back in the body.

**The formatter must stay nil.** Every generated `Encode<Method>Error` hands a NAMED error
(`BadRequest`, `Conflict`, `NotFound`, `ServiceUnavailable`, ...) to a non-nil formatter INSTEAD
of building its generated `New<Method><Error>ResponseBody`, and the named error types' `Error()`
returns `""` — so a formatter turns every named error into a generic
`{name,id,message,temporary,timeout,fault}` body with an empty message, no `code` and no
`reason`. That shipped briefly (d206a88ba) and is pinned against by
`named_error_body_test.go`, which drives named errors from the connections, briefs, audiences
and health servers through the real mux and requires the body to be byte for byte the generated
body encoded by `goahttp.ResponseEncoder`.

The encoder is `goahttp.ResponseEncoder` except for one type: a `*goahttp.ErrorResponse` — what
Goa's default error path renders for every non-named error, and a type no named error or result
ever encodes as — whose `name` is a decoder-validation name (the six value-echoing ones,
`invalid_pattern`, `invalid_length`, `invalid_range`, `invalid_enum_value`, `invalid_format`,
`invalid_field_type`, plus `missing_field` and `missing_payload`, because `goa.MergeErrors` keeps
the FIRST part's name). Its message is split on `"; "` only OUTSIDE Go-quoted strings — Goa
formats every echoed value with `%q`/`%#v`, so a value cannot forge a separator — and each part is
rewritten on its own: a value-echoing part, recognized by the fixed prefix of Goa's format that
precedes the value, becomes `<field> <fixed sentence>` (the field is a design constant); a
`missing_field`/`missing_payload` part is kept verbatim only when the whole part has exactly that
shape; anything else, including a part after an unterminated quote, becomes
`a field failed validation`. Status, name, id and flags are unchanged. Nothing is buffered and the
`ResponseWriter` is not wrapped, so streaming, headers, Content-Length and content negotiation are
Goa's own. `decode_payload` and every error a service method returns keep Goa's message.
`validation_echo_test.go` drives a marker-bearing id through the real mux to all five
`campaign-ref` routes and asserts no 400 body contains it; `TestNonEchoingResponseEncoder` pins the
per-part rules.

A **format** error ends the sanitized message: Goa appends a format validator's parse error to
the quoted value unquoted (FormatUUID's `uuid: <value>: <cause>`), so nothing after a format part is
trusted — the part is rewritten and anything that followed it becomes one generic sentence.

The nil formatter is race-free on the pinned goa (**v3.34.0**). Before goa v3.29,
`goahttp.ErrorEncoder` assigned the default formatter inside the closure it returns, on each
non-named error, so concurrent error responses on one endpoint wrote that captured variable
unsynchronized (always the same value, but a race `-race` reported). Goa moved the nil check out of
the closure, so the default is resolved once per generated handler. The race was recorded as
accepted at v3.25.3 and removed by the goa bump; `error_encoder_race_test.go`
(`TestErrorEncoder_ConcurrentNonNamedErrors_NoRace`) drives concurrent non-named errors (UUID-format
400s) through one endpoint of the real mux and fails under `-race` on an affected goa — verified to
report the race on v3.25.3 — so goa must not be pinned below v3.29.

Since goa v3.31 two message shapes the sanitizer reads changed. `invalid_length` no longer formats
the value (`length of <field> must be at least|at most <n> but got <len>`); the part is still
rewritten whole, so the rejected input's length is not disclosed either. And a required field
missing from a nested object is reported under that object's design-derived path
(`"refresh_token" is missing from body.credentials`, `... from body.keywords[*]`) instead of
`body`; such a part is kept verbatim — the context must be a request location or a `body.` path,
anything else fails closed. Nested pattern/length/enum parts likewise name the full path
(`body.config.account_id`).

## Mounting the audience-builder service (LFXV2-2770)

`server.go` mounts the generated audience-builder endpoints alongside the rest. Its paths must
stay in step with the chart: the HTTPRoute regex and the Heimdall RuleSet enumerate the seventeen
leaves individually, and Heimdall is default-deny, so an endpoint mounted here but absent from
either chart file is UNREACHABLE through the gateway rather than merely unauthorized — which
presents to a caller as a 404 from the edge, not as a missing permission. See
[HTTPRoute](../kubernetes/httproute.md) and [RuleSet](../kubernetes/ruleset.md).

See [cmd/campaign-service](../../../cmd/campaign-service).
