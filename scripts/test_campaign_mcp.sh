#!/bin/bash

# Copyright The Linux Foundation and each contributor to LFX.
# SPDX-License-Identifier: MIT

# Protocol smoke test of cmd/campaign-mcp over stdio. It needs no campaign service and no
# real token: the origin defaults to a port nothing listens on, so the one tool call it makes
# must come back as a mapped "unreachable" tool error with the process still up. Pass
# CAMPAIGN_MCP_API_URL and CAMPAIGN_MCP_LFX_TOKEN to point it at a real service instead; the
# tool call is then a read of the project's upcoming events (never a write).
#
#   ./scripts/test_campaign_mcp.sh [--debug]

set -e
set -o pipefail

cd "$(dirname "$0")/.."

DEBUG_FLAG=""
if [[ "$1" == "--debug" || "$1" == "-d" ]]; then
	DEBUG_FLAG="-debug"
fi

BIN=./bin/campaign-mcp
if [ ! -x "$BIN" ]; then
	echo "Building campaign-mcp..."
	make build-mcp
fi

export CAMPAIGN_MCP_API_URL="${CAMPAIGN_MCP_API_URL:-http://127.0.0.1:9}"
export CAMPAIGN_MCP_LFX_TOKEN="${CAMPAIGN_MCP_LFX_TOKEN:-smoke}"
PROJECT="${CAMPAIGN_MCP_SMOKE_PROJECT:-tlf}"

INIT='{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"smoke","version":"0"}}}'
INITED='{"jsonrpc":"2.0","method":"notifications/initialized"}'

# run sends the handshake then the given messages, and prints the server's stdout.
run() {
	(
		printf '%s\n' "$INIT" "$INITED" "$@"
		sleep 1
	) | "$BIN" $DEBUG_FLAG 2>/dev/null
}

fail() {
	echo "FAIL: $1" >&2
	exit 1
}

echo "=== Test 1: initialize"
OUT="$(run)"
echo "$OUT" | grep '"id":1' | grep -q '"serverInfo"' || fail "no initialize result"
echo "$OUT" | grep '"id":1' | grep -q '"name":"campaign-mcp"' || fail "serverInfo.name is not campaign-mcp"
echo "ok"

echo "=== Test 2: tools/list names every default tool"
OUT="$(run '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}')"
LIST="$(echo "$OUT" | grep '"id":2')"
[ -n "$LIST" ] || fail "no tools/list result"
for tool in list_upcoming_events list_audience_lists discover_audience_lists get_audience_suppressions get_event_registrants describe_audience_lists preview_audience_count find_brief attach_audience_lists \
    read_email_guidance generate_email_copy get_email_configuration resolve_email_configuration validate_email_configuration approve_email_configuration stage_email_draft; do
	echo "$LIST" | grep -q "\"name\":\"$tool\"" || fail "tools/list lacks $tool"
done
echo "$LIST" | grep -q '"readOnlyHint":false' || fail "attach_audience_lists is not marked as a write"
echo "ok (16 tools)"

echo "=== Test 3: an unknown tool is an error, not a crash"
OUT="$(run '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"send_email","arguments":{}}}' '{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}')"
echo "$OUT" | grep '"id":2' | grep -Eq '"error"|"isError":true' || fail "unknown tool did not error"
echo "$OUT" | grep -q '"id":3' || fail "the server did not answer after the unknown tool"
echo "ok"

echo "=== Test 4: list_upcoming_events answers through the mapped error path"
OUT="$(run "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":{\"name\":\"list_upcoming_events\",\"arguments\":{\"project_id\":\"$PROJECT\"}}}" '{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}')"
CALL="$(echo "$OUT" | grep '"id":2')"
[ -n "$CALL" ] || fail "no tools/call result"
if echo "$CALL" | grep -q '"isError":true'; then
	echo "$CALL" | grep -q 'failed to list upcoming events: ' || fail "tool error is not the mapped text: $CALL"
	echo "ok (mapped tool error: $(echo "$CALL" | sed -n 's/.*"text":"\([^"]*\)".*/\1/p' | head -c 160))"
else
	echo "$CALL" | grep -q '"events"' || fail "tool result has no events: $CALL"
	echo "ok (live events read)"
fi
echo "$OUT" | grep -q '"id":3' || fail "the server did not answer after the tool call"

echo ""
echo "All campaign-mcp smoke tests passed."
