---
type: "Go Package"
title: "cmd/campaign-mcp"
description: "Stdio MCP server exposing the audience-builder, brief and email-configuration endpoints as sixteen schema-driven tools for one operator's MCP client, calling the service over HTTP with the caller's own LFX token; attach_audience_lists is a dry run unless confirm is true, approve_email_configuration refuses without confirm, and stage_email_draft leaves a HubSpot draft (the natural-language email work, Phases A and B)."
resource: "cmd/campaign-mcp"
---

# cmd/campaign-mcp

The service's MCP surface, Phase A of the natural-language email work (the "MCP Server" box
in `docs/architecture.md`). One operator runs it beside their MCP client (Claude Code, Claude
Desktop) and the client's model drives the audience builder through typed tools instead of
hand-written HTTP calls. The tool implementations live in
[internal/mcptools](internal-mcptools.md); this command is flags, the allowlist, the server
and the stdio run loop.

## Usage

    make build-mcp
    CAMPAIGN_MCP_API_URL=https://<lfx api gateway> CAMPAIGN_MCP_LFX_TOKEN="$(lfx auth token)" ./bin/campaign-mcp
    CAMPAIGN_MCP_API_URL=http://localhost:8080 CAMPAIGN_MCP_LFX_TOKEN=local ./bin/campaign-mcp   # local service, mock principal
    make smoke-mcp                                                                               # scripts/test_campaign_mcp.sh

Flags and their environment variables: `-mode` (`stdio`; `http` exits "not implemented"),
`-api_url` / `CAMPAIGN_MCP_API_URL` (scheme and host only), `-lfx_token` /
`CAMPAIGN_MCP_LFX_TOKEN` (the variable wins over the flag, because a flag value shows in process
listings), `-tools` / `CAMPAIGN_MCP_TOOLS` (comma-separated allowlist, default every tool; an
unknown name refuses to start), `-timeout` / `CAMPAIGN_MCP_TIMEOUT` (default and at most 150s,
the longest per-tool deadline; it is a ceiling that can only shorten them), `-debug` / `CAMPAIGN_MCP_DEBUG`. Logs are JSON on stderr, one INFO line per tool call;
stdout is the MCP transport. The SDK's own session events are logged only under `-debug`.

At startup the token's `exp` claim is read **without verification** and an expired JWT is
refused with the `lfx auth token` hint. That peek decides nothing else: the service verifies
the token. A value that is not a JWT passes, because the local service with
`JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL` accepts any token.

## Auth path

A plain HTTP client of the campaign service through the gateway, with the caller's LFX bearer
token on every request. The binary holds no HubSpot credential, opens no database, and
bypasses neither Heimdall nor OpenFGA: a project the operator lacks `campaign_manager` on
answers 403, mapped to "access denied: you need campaign_manager on this project".

## Tools

| Tool | Writes | Wraps |
| --- | --- | --- |
| `list_upcoming_events` | no | `GET audience-builder/events` |
| `list_audience_lists` | no | `GET audience-builder/lists/search?q` |
| `discover_audience_lists` | no (slow, 120s) | `POST audience-builder/discover` |
| `get_audience_suppressions` | no | `GET audience-builder/suppression-lists` |
| `get_event_registrants` | no | `GET suppression-lists?registrants_event=` then `POST preview-count` when the list exists but reports no size |
| `describe_audience_lists` | no | `POST audience-builder/lists/describe` (1..25 ids) |
| `preview_audience_count` | no | `POST audience-builder/preview-count` (1..50 ids) |
| `find_brief` | no | `GET briefs?event_slug&delivery_type&stage`; 404 says the brief has not been generated yet |
| `attach_audience_lists` | **yes** | `POST audience-builder/attach-existing`, only with `confirm: true` |
| `read_email_guidance` | no | the embedded procedure (`internal/mcptools/guidance/email_configuration.md`) |
| `generate_email_copy` | no | `POST briefs/{b}/email-copy`; assembles `body_html` from the sections |
| `get_email_configuration` | no | `GET briefs/{b}/email-config`; the current version after a 409. When staged, also one `GET jobs/{id}` read, reported as `staged_job` (status and draft URL), which is how a lost stage answer is recovered |
| `resolve_email_configuration` | the configuration row only | `POST briefs/{b}/email-config/resolve` |
| `validate_email_configuration` | the configuration row only | `POST briefs/{b}/email-config/validate` |
| `approve_email_configuration` | the configuration row only | `POST .../email-config/approve`, only with `confirm: true` and a version |
| `stage_email_draft` | **yes** (a HubSpot draft) | `POST .../email-config/stage`, then polls `get-job` up to 90s |

`attach_audience_lists` always writes a new `campaign_audiences` row, which replaces the brief's
current audience, and can create lists in the real portal: `LFX Standard Suppressions - <project>`
when every standard suppression id is listed, plus one `<edition> - Current Registrants` per
edition named. With
`confirm` false (the default) it makes **no request** and returns a dry run: what would be
recorded, which lists may be created, and that it must be shown to the operator first. The
tool's annotations say so (`readOnlyHint: false`, `destructiveHint: true`,
`idempotentHint: true`). Resolve and validate write only the configuration row
(`destructiveHint: false`, `idempotentHint: true`). Approve and stage are
`idempotentHint: false`: one approval, one draft. Both are also `destructiveHint: true`, so
MCP clients put them to the operator: approval lets stage write HubSpot, and stage records a
new audience row that replaces the brief's current one, like attach. Every
other tool is `readOnlyHint: true`.

`project_id` should be the project **slug**: the standing suppression list is named from the
exact string passed, and a UUID can answer 503 when the HubSpot connection is keyed on the slug.

## Error mapping

Every failure is a tool error (`isError: true`) with one operator-facing sentence from
`friendlyAPIError`: 400 "invalid request: <service message>", 401 "token not accepted; refresh
it (`lfx auth token`) and restart", 403 "access denied", 404 "not found: <message>" (find_brief:
"generate the brief first"), 409 "conflict: <message>. Do not retry blindly; a list holding a
standing name cannot be reused", 413, 500 "internal error", 502/504 "gateway could not reach the
service", 503 "HubSpot not configured or an upstream is down". A request that never got an
HTTP answer is "campaign service unreachable at <host>: timeout | connection refused |
connection failed", classified from the error type and never quoted, because a transport error
carries the URL and query. Cheap 400s are avoided client-side: `list_ids` bounds, exactly one of
`master_list_id` / `include_list_ids`, and an edition must name the event and carry its year
(the `audience.RegistrantsEditionOK` rule, copied so the binary never imports
`internal/audience`).

## What it never does

Send or schedule an email; run `compose-master`, the custom-audience endpoints, the wizard or
any brief write; touch Postgres or HubSpot directly; log the token, a request or response body,
a search term, an event URL, an inclusion summary or brief contents.

## Tests

`cmd/campaign-mcp/main_test.go` drives `newServer` over `mcp.NewInMemoryTransports()`:
`tools/list` equals the allowlist, every tool has annotations, only `attach_audience_lists`
lacks `readOnlyHint`, a call with no clients installed is a tool error rather than a protocol
error, and a missing required argument is refused by the schema. `parseOptions` and
`checkTokenExpiry` are table-tested. `scripts/test_campaign_mcp.sh` pipes JSON-RPC through the
built binary against an origin nothing listens on: initialize, `tools/list` with all sixteen
tools, an unknown tool, and one `list_upcoming_events` call that must come back as the mapped
"unreachable" tool error with the process still answering.

## Phase B

The email-configuration tools turn a plain-words instruction into an approved HubSpot draft. The
connected model reads `read_email_guidance` (the whole "prompt": no hardcoded questions, no list
names), extracts only what the operator stated, and relays the server's `missing[]` questions
verbatim; the service resolves, validates, approves and stages deterministically (see
[Email configuration](../architecture/email-configuration.md)). `approve_email_configuration`
refuses locally, with no request, unless `confirm` is true and a version is given, and the
guidance allows that only on the operator's explicit yes. `create_brief` was cut: the operator
creates the brief in LFX One, whose BFF approves it on save, and `find_brief` locates it.

An HTTP (Streamable) mode, with MCP-audience JWT verification and per-caller token exchange plus
the Helm resources, is a separate follow-up; stdio covers one operator's session.
