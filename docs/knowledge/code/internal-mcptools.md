---
type: "Go Package"
title: "internal/mcptools"
description: "The campaign-mcp tool implementations: typed MCP handlers over the generated Goa clients, package-level JSON output structs, the operator-facing error mapping by Goa error name or recorded HTTP status, per-tool timeouts, the confirm-gated attach, and the one-INFO-line-per-call logging."
resource: "internal/mcptools"
---

# internal/mcptools

The tools [cmd/campaign-mcp](cmd-campaign-mcp.md) serves. Named `mcptools`, not `mcp`, so
it never shadows the SDK import (`github.com/modelcontextprotocol/go-sdk/mcp`).

## Handler contract

Every tool is `func handleX(ctx, _ *mcp.CallToolRequest, args XArgs) (*mcp.CallToolResult,
XResult, error)`, registered by `RegisterX(server)` through `mcp.AddTool`, which derives the
input and output JSON schemas from the structs: a `json` tag without `omitempty` is a required
property, the `jsonschema` tag is its description. `Register(server, name)` and `ToolNames`
give the command its allowlist in `tools/list` order.

- Success: `jsonResult(out)` renders one `TextContent` block of indented JSON, and the same
  value is returned as the typed output the SDK validates and attaches as structured content.
- Failure: `toolError(msg)` returns `isError: true` with `msg` as the only content, and a **nil
  Go error**. A Go error would reach the client as the SDK's generic text; an `isError` result
  also skips output validation, so the zero output never fails the schema.
- Output structs are package-level with `json` tags, because the generated Goa types carry
  none. Optional numbers are pointers; every slice is non-nil (`[]T{}`) so `array` validates.

## Clients and auth

`Config{APIURL, LFXToken, Timeout, Debug}` → `NewClients` → `Clients{AudienceBuilder, Briefs}`,
the generated endpoint clients built over one `http.Client{Timeout}` wrapped in `statusDoer`.
The doer records the last HTTP status into a pointer carried by the request context
(`withStatus`), because the generated decoders answer an unexpected status (a gateway 403 or
502 with a text body) with an untyped error, and the status is then the only thing to map.
`APIURL` must be scheme and host only (`parseOrigin`): the clients build every path. The token
goes on every payload's `BearerToken`; the generated encoder adds the `Bearer ` prefix.
`SetClients` installs the clients once at startup (tests install a fake); a handler with none
installed answers "campaign-mcp is not configured".

## Error mapping

`upstreamStatus(recorded, err)`: `errors.As` to `interface{ error; GoaErrorName() string }`
→ name → status (`BadRequest` 400, `Unauthorized` 401, `Forbidden` 403, `NotFound` 404,
`Conflict` 409, `PreconditionFailed` 412, `PayloadTooLarge` 413, `PreconditionRequired` 428,
`InternalServerError` and `ComposePartial` 500, `ServiceUnavailable` 503; an unlisted name uses
the recorded status), with the message read by reflection from the `Message` field every
generated error type has. Anything else maps by the recorded status; 0 means no HTTP answer.
`friendlyAPIError(op, host, recorded, err)` turns that into the one sentence the operator
reads; a transport error is classified (`transportReason`: deadline or `net.Error` timeout,
`dial` → "connection refused", else "connection failed") and never quoted, because
`err.Error()` carries the URL and query. A 2xx that fails to decode says the client and
service versions may differ.

## Timeouts and logging

`callTimeout(tool)`: 30s default, `discover_audience_lists` 120s, `preview_audience_count` and
`describe_audience_lists` 60s, `attach_audience_lists` the whole ceiling (its work grows with the
editions it names), each capped by the configured
`Timeout`, which is also the `http.Client` hard bound. `Clients.start` opens a `call` holding
the deadline context and the status pointer; `call.ok(counts...)` logs one INFO line (`tool`,
`project_id`, `status`, `elapsed_ms`, result counts) and `call.fail(op, err)` one ERROR line
with the mapped `status` and `goa_error` name, per
[Logging conventions](../architecture/logging-conventions.md). Never logged: the token, a
body, `q`, `event_url`, `inclusion_summary`, brief contents, or list names at ERROR.

## Client-side pre-checks

Cheap 400s are refused before any request: `project_id` present; `list_ids` within 1..25
(describe) or 1..50 (preview); `q`, `event_slug`, `brief_id` present; `delivery_type` one of
the design enum; `event_url` an http(s) URL; exactly one of `master_list_id` /
`include_list_ids`; and every edition passing `registrantsEditionOK`, a copy of
`audience.RegistrantsEditionOK` (a letter plus a 19xx/20xx year not inside a longer digit
run), so the package never imports `internal/audience` and its HubSpot and Postgres deps.

## get_event_registrants

Composes existing reads: `suppression-lists?registrants_event=<edition>` → the row with
`category == "current_registrants"` → `exists = list_id != ""`. When the list exists and
`count` (default true) is on and HubSpot reported no size, `preview-count` is called with
exactly that list id. `will_create` is passed through, and the note says that only an attach
or compose naming the edition creates the list. Names and counts only, never people. A
standalone find-or-create endpoint (A.1 in the handover) is not part of this.

## attach_audience_lists (confirm rule)

`confirm` defaults false: the handler makes **no request** and returns `{dry_run: true,
would_record: {brief_id, master_list_id | include_list_ids, suppression_list_ids,
current_registrants_events}, may_create: ["LFX Standard Suppressions - <project> (only when
every standard suppression list id is listed)", "<edition> - Current Registrants" per
edition], next: "...call again with confirm=true"}`. Only `confirm: true` POSTs
`attach-existing`, with the first edition as `current_registrants_event` and the rest as
`current_registrants_events`; the result is the recorded master, the suppression ids as
recorded (the standing list's id in place of the standard set), the standing list when one
was used, and the audience row. The dry-run names are the plain forms; the service may cut and
tag an edition too long for a HubSpot list name.

## Email configuration tools (`email_config.go`)

Seven tools over the briefs service's email-configuration methods. The input is the service's
`EmailConfigurationInput` with every field a pointer or a nil-able slice, so an unstated field is
**not sent** and the service keeps what an earlier resolve stated; `clear` names the fields to
withdraw (an empty value cannot: the wire drops an empty array and an empty address fails its format). The output flattens the configuration for the operator: sender, subject, send lists
and suppressions as "name (id)", template, schedule, the `missing[]` questions with candidates,
warnings and the summary lines.

- `approve_email_configuration` makes no request unless `confirm` is true and `config_version`
  is at least 1.
- `stage_email_draft` polls `get-job` every 2s for up to 90s (the call's deadline is 150s) and
  copies the HubSpot draft URL, warnings and error from the job's `hubspot` result; a job still
  running when the wait ends is reported with its status and id.
- `generate_email_copy` assembles `body_html` from the copy sections: an HTML section as it is, a
  text section as an escaped paragraph, a button as an escaped link. The dispatcher sanitises the
  body when it stages it.
- Timeouts: resolve and validate 60s, generate 120s, stage 150s. `DefaultTimeout` (the
  configured ceiling's default and maximum) is 150s, so stage is never cut short.

## Tests

`fake_test.go` is an `httptest.Server` keyed `"METHOD /path"` that asserts the test bearer
token on every request and records method, path, query and body. Table tests cover each
tool's happy path (text block equals the indented JSON of the typed output), the pre-checks
(zero requests), every mapped status including a gateway 403 with a text body and a 50ms
timeout, the registrants composition (year rule, `will_create`, reported size, preview-count
with exactly `[list_id]`, `count: false`), and attach's dry run, exclusivity checks, confirmed
body and 409 text. `helpers_test.go` pins the error text per generated error type and the
edition rule.

## Recorded status and transport failures

`statusDoer` resets the recorded status to 0 before each request, because one call can make
several requests on one pointer (`get_event_registrants` reads, then counts). An untyped error
that a deadline, a cancellation, a network error or a truncated body explains is a transport
failure even when headers arrived (`isTransportFailure`), so a body that never finished is never
reported as a version mismatch. `get_event_registrants` reports an empty list id as absence only
when the service says `will_create`; otherwise HubSpot's search failed and it says so. A failed
count keeps the list it found and notes the missing count. `attach_audience_lists` refuses a blank
id in any list argument rather than dropping it.

Any transport failure on a confirmed `attach_audience_lists` -- a refused connection, a call
cancelled first, a timeout -- is reported as **unconfirmed**: it may or may not have been
recorded, and the attach is safe to repeat (it re-records the same lists and reuses the standing
ones). Whether the request reached the service is never claimed either way, because it cannot be
known reliably from the client: the transport writes on its own goroutine and can finish after
`Do` returns, and a write that fails partway still sent bytes. An earlier version tracked
`httptrace` `WroteRequest` for this and raced with that goroutine; it was removed.
