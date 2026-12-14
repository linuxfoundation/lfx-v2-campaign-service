# 2026-12-15 — campaign-mcp: stdio MCP server over the audience builder (Phase A)

**Creation** — `cmd/campaign-mcp` and `internal/mcptools` add an MCP server, over stdio, that
exposes nine audience-builder and brief endpoints as schema-driven tools for one operator's MCP
client: `list_upcoming_events`, `list_audience_lists`, `discover_audience_lists`,
`get_audience_suppressions`, `get_event_registrants`, `describe_audience_lists`,
`preview_audience_count`, `find_brief` and `attach_audience_lists`. It is a plain HTTP client of
the service through the gateway with the caller's own LFX bearer token
(`CAMPAIGN_MCP_API_URL`, `CAMPAIGN_MCP_LFX_TOKEN`): no HubSpot credential, no database, and
neither Heimdall nor OpenFGA is bypassed. Pointed at `http://localhost:8080` it works against a
local service running with the mock principal.

Only `attach_audience_lists` writes, and it makes no request unless `confirm` is true: the
default is a dry run naming what would be recorded and which standing lists
(`LFX Standard Suppressions - <project>`, `<edition> - Current Registrants`) may be created in
the real portal. `get_event_registrants` composes `suppression-lists?registrants_event=` with
`preview-count` and creates nothing; the standalone find-or-create endpoint (A.1) was cut.

Errors reach the operator as one mapped sentence per Goa error name or recorded HTTP status;
a transport error is classified and never quoted. Per-tool deadlines (30s, discover 120s,
preview/describe 60s, attach 120s (the whole ceiling)) are capped by the configured timeout.
One INFO log line per call on stderr, never the token, a body, a query or a list name at ERROR.

`github.com/modelcontextprotocol/go-sdk` v1.9.1 joins `go.mod`. `make build-mcp`, `make run-mcp`
and `make smoke-mcp` (`scripts/test_campaign_mcp.sh`, a jq-free JSON-RPC pipe through the built
binary) are new; `build-mcp` is part of `make all`. `docs/architecture.md` now names the "MCP
Server" box as this command, and `docs/api-catalog.md` no longer says the audience builder has
thirteen endpoints that never write an audience row (it has seventeen; `compose-master` and
`attach-existing` record one). HTTP mode (Streamable HTTP, MCP-audience JWT, per-caller token
exchange, Helm) is a follow-up; Phase B adds the email-configuration tools to this binary.
