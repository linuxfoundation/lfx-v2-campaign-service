// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/mcptools"
)

func env(values map[string]string) func(string) string {
	return func(k string) string { return values[k] }
}

func TestParseOptionsDefaultsFromTheEnvironment(t *testing.T) {
	opts, err := parseOptions(nil, env(map[string]string{
		envAPIURL: "http://localhost:8080", envToken: "local",
	}), io.Discard)
	require.NoError(t, err)
	assert.Equal(t, modeStdio, opts.mode)
	assert.Equal(t, "http://localhost:8080", opts.cfg.APIURL)
	assert.Equal(t, "local", opts.cfg.LFXToken)
	assert.Zero(t, opts.cfg.Timeout)
	assert.False(t, opts.cfg.Debug)
	assert.Len(t, opts.enabled, len(mcptools.ToolNames))
	for _, name := range mcptools.ToolNames {
		assert.True(t, opts.enabled[name], name)
	}
}

func TestParseOptionsFlagsAndAllowlist(t *testing.T) {
	opts, err := parseOptions([]string{"-api_url", "https://api.lfx.dev", "-lfx_token", "flag-token", "-tools", "list_upcoming_events, find_brief", "-timeout", "45s", "-debug"}, env(nil), io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "https://api.lfx.dev", opts.cfg.APIURL)
	assert.Equal(t, "flag-token", opts.cfg.LFXToken)
	assert.Equal(t, 45*time.Second, opts.cfg.Timeout)
	assert.True(t, opts.cfg.Debug)
	assert.Equal(t, map[string]bool{"list_upcoming_events": true, "find_brief": true}, opts.enabled)
}

func TestParseOptionsEnvironmentTokenWinsOverTheFlag(t *testing.T) {
	opts, err := parseOptions([]string{"-lfx_token", "flag-token"}, env(map[string]string{envToken: "env-token", envDebug: "true"}), io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "env-token", opts.cfg.LFXToken)
	assert.True(t, opts.cfg.Debug)
}

func TestParseOptionsRefusesBadInput(t *testing.T) {
	var stderr bytes.Buffer
	_, err := parseOptions([]string{"-tools", "send_email"}, env(nil), &stderr)
	assert.ErrorContains(t, err, `unknown tool "send_email"`)
	_, err = parseOptions([]string{"-timeout", "soon"}, env(nil), &stderr)
	assert.ErrorContains(t, err, "invalid timeout")
	_, err = parseOptions([]string{"-mode", "grpc"}, env(nil), &stderr)
	assert.ErrorContains(t, err, "unknown -mode")
	_, err = parseOptions([]string{"extra"}, env(nil), &stderr)
	assert.ErrorContains(t, err, "unexpected argument")
	_, err = parseOptions([]string{"-tools", " , "}, env(nil), &stderr)
	assert.ErrorContains(t, err, "allowlist is empty")
}

func signedToken(t *testing.T, exp time.Time) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "test", "exp": exp.Unix()})
	s, err := tok.SignedString([]byte("test-only"))
	require.NoError(t, err)
	return s
}

func TestCheckTokenExpiry(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	assert.NoError(t, checkTokenExpiry("local", now), "a non-JWT token is the local service's mock principal")
	assert.NoError(t, checkTokenExpiry(signedToken(t, now.Add(time.Hour)), now))
	err := checkTokenExpiry(signedToken(t, now.Add(-time.Minute)), now)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "expired at 2026-12-14T11:59:00Z")
	assert.Contains(t, err.Error(), "lfx auth token")
}

func TestNewServerListsTheAllowlistWithAnnotations(t *testing.T) {
	enabled, err := parseTools("")
	require.NoError(t, err)
	server := newServer(enabled, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	clientT, serverT := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverT, nil)
	require.NoError(t, err)
	defer func() { _ = ss.Close() }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientT, nil)
	require.NoError(t, err)
	defer func() { _ = cs.Close() }()

	listed, err := cs.ListTools(ctx, nil)
	require.NoError(t, err)
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
		require.NotNil(t, tool.Annotations, tool.Name)
		require.NotNil(t, tool.InputSchema, tool.Name)
		switch tool.Name {
		case "attach_audience_lists":
			// Destructive: the attach's new audience row replaces the brief's current one.
			assert.False(t, tool.Annotations.ReadOnlyHint, tool.Name)
			require.NotNil(t, tool.Annotations.DestructiveHint, tool.Name)
			assert.True(t, *tool.Annotations.DestructiveHint, tool.Name)
			assert.True(t, tool.Annotations.IdempotentHint, tool.Name)
		case "resolve_email_configuration", "validate_email_configuration":
			// They write only the configuration row.
			assert.False(t, tool.Annotations.ReadOnlyHint, tool.Name)
			require.NotNil(t, tool.Annotations.DestructiveHint, tool.Name)
			assert.False(t, *tool.Annotations.DestructiveHint, tool.Name)
			assert.True(t, tool.Annotations.IdempotentHint, tool.Name)
		case "approve_email_configuration", "stage_email_draft":
			// Writes that must not be retried blindly: one approval, one draft. Both are
			// destructive so MCP clients put them to the operator: stage replaces the brief's
			// audience, as attach does, and approval is what lets stage write HubSpot.
			assert.False(t, tool.Annotations.ReadOnlyHint, tool.Name)
			require.NotNil(t, tool.Annotations.DestructiveHint, tool.Name)
			assert.True(t, *tool.Annotations.DestructiveHint, tool.Name)
			assert.False(t, tool.Annotations.IdempotentHint, tool.Name)
		default:
			assert.True(t, tool.Annotations.ReadOnlyHint, tool.Name)
		}
	}
	assert.ElementsMatch(t, mcptools.ToolNames, names, "the SDK lists tools sorted by name")

	// Without installed clients a call is a tool error, not a protocol error, and the typed
	// output is skipped so the empty result never fails output validation.
	mcptools.SetClients(nil)
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "list_upcoming_events", Arguments: map[string]any{"project_id": "tlf"}})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	require.Len(t, res.Content, 1)
	assert.Contains(t, res.Content[0].(*mcp.TextContent).Text, "not configured")

	// A missing required argument is refused by the schema before the handler runs.
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "find_brief", Arguments: map[string]any{"project_id": "tlf"}})
	require.NoError(t, err)
	assert.True(t, res.IsError)
}

func TestNewServerHonoursTheAllowlist(t *testing.T) {
	enabled, err := parseTools("find_brief")
	require.NoError(t, err)
	server := newServer(enabled, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx := context.Background()
	clientT, serverT := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverT, nil)
	require.NoError(t, err)
	defer func() { _ = ss.Close() }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientT, nil)
	require.NoError(t, err)
	defer func() { _ = cs.Close() }()

	listed, err := cs.ListTools(ctx, nil)
	require.NoError(t, err)
	require.Len(t, listed.Tools, 1)
	assert.Equal(t, "find_brief", listed.Tools[0].Name)
}
