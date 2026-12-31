// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Command campaign-mcp serves the campaign service's audience-builder and brief endpoints as
// MCP tools over stdio, for one operator's MCP client (Claude Code, Claude Desktop, ...):
//
//	CAMPAIGN_MCP_API_URL=https://<lfx gateway> CAMPAIGN_MCP_LFX_TOKEN="$(lfx auth token)" ./bin/campaign-mcp
//	CAMPAIGN_MCP_API_URL=http://localhost:8080 CAMPAIGN_MCP_LFX_TOKEN=local ./bin/campaign-mcp   # local service, mock principal
//
// It is a plain HTTP client of the service with the caller's own LFX bearer token: it holds
// no HubSpot credential, opens no database, and bypasses neither Heimdall nor OpenFGA. Every
// audience tool but attach_audience_lists is read-only, and that one makes no request unless its
// `confirm` argument is true. The natural-language email tools (read_email_guidance first)
// resolve, validate, approve and stage one brief's email configuration; approval needs
// confirm=true on the operator's explicit yes, and staging creates a HubSpot DRAFT only.
// Nothing here sends or schedules an email.
//
// Flags: -mode (stdio; http is a follow-up), -api_url, -lfx_token, -tools (comma-separated
// allowlist, default every tool), -timeout, -debug. Each has an environment variable
// (CAMPAIGN_MCP_API_URL, CAMPAIGN_MCP_LFX_TOKEN, CAMPAIGN_MCP_TOOLS, CAMPAIGN_MCP_TIMEOUT,
// CAMPAIGN_MCP_DEBUG); for the token the variable wins over the flag, because a flag value
// shows in process listings. Logs are JSON on stderr; stdout is the MCP transport.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/mcptools"
)

// Build-time variables set via -ldflags.
var (
	version = "dev"
)

const (
	envAPIURL  = "CAMPAIGN_MCP_API_URL"
	envToken   = "CAMPAIGN_MCP_LFX_TOKEN"
	envTools   = "CAMPAIGN_MCP_TOOLS"
	envTimeout = "CAMPAIGN_MCP_TIMEOUT"
	envDebug   = "CAMPAIGN_MCP_DEBUG"

	modeStdio = "stdio"
	modeHTTP  = "http"
)

// options is what parseOptions resolves from flags and environment.
type options struct {
	mode    string
	cfg     mcptools.Config
	enabled map[string]bool
}

func main() {
	opts, err := parseOptions(os.Args[1:], os.Getenv, os.Stderr)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "campaign-mcp:", err)
		os.Exit(2)
	}
	if opts.mode == modeHTTP {
		_, _ = fmt.Fprintln(os.Stderr, "campaign-mcp: http mode is not implemented in Phase A; run with -mode stdio")
		os.Exit(2)
	}

	level := slog.LevelInfo
	if opts.cfg.Debug {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	if err := checkTokenExpiry(opts.cfg.LFXToken, time.Now()); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "campaign-mcp:", err)
		os.Exit(2)
	}
	clients, err := mcptools.NewClients(opts.cfg, logger)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "campaign-mcp:", err)
		os.Exit(2)
	}
	mcptools.SetClients(clients)

	// The SDK logs every session event at INFO; keep that to debug runs so a normal run's
	// stderr holds only the one line per tool call.
	sdkLogger := logger
	if !opts.cfg.Debug {
		sdkLogger = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}
	server := newServer(opts.enabled, sdkLogger)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger.Info("campaign-mcp serving over stdio", "version", version, "api_host", clients.Host(), "tools", len(opts.enabled))
	if err := server.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("campaign-mcp stopped", "error", err.Error())
		os.Exit(1)
	}
}

// parseOptions reads flags and environment. getenv is injected for tests.
func parseOptions(args []string, getenv func(string) string, stderr io.Writer) (options, error) {
	fs := flag.NewFlagSet("campaign-mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mode := fs.String("mode", modeStdio, "transport: stdio (http is not implemented in Phase A)")
	apiURL := fs.String("api_url", getenv(envAPIURL), "campaign service origin, scheme and host only ("+envAPIURL+")")
	tokenFlag := fs.String("lfx_token", "", "LFX bearer token; prefer "+envToken+", which wins over this flag")
	toolsFlag := fs.String("tools", getenv(envTools), "comma-separated tool allowlist ("+envTools+"); default every tool: "+strings.Join(mcptools.ToolNames, ","))
	timeoutFlag := fs.String("timeout", getenv(envTimeout), "HTTP timeout per request, e.g. 120s ("+envTimeout+"); default "+mcptools.DefaultTimeout.String())
	debug := fs.Bool("debug", parseBool(getenv(envDebug)), "log at DEBUG level ("+envDebug+")")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	if fs.NArg() > 0 {
		return options{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}

	switch *mode {
	case modeStdio, modeHTTP:
	default:
		return options{}, fmt.Errorf("unknown -mode %q: stdio or http", *mode)
	}

	token := strings.TrimSpace(getenv(envToken))
	if token == "" {
		token = strings.TrimSpace(*tokenFlag)
	}

	var timeout time.Duration
	if s := strings.TrimSpace(*timeoutFlag); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil {
			return options{}, fmt.Errorf("invalid timeout %q: use a duration such as 120s", s)
		}
		timeout = d
	}

	enabled, err := parseTools(*toolsFlag)
	if err != nil {
		return options{}, err
	}

	return options{
		mode: *mode,
		cfg: mcptools.Config{
			APIURL:   strings.TrimSpace(*apiURL),
			LFXToken: token,
			Timeout:  timeout,
			Debug:    *debug,
		},
		enabled: enabled,
	}, nil
}

// parseTools turns the allowlist into a set. Empty or "all" enables every tool; an unknown
// name is an error, so a typo never silently drops a tool.
func parseTools(list string) (map[string]bool, error) {
	enabled := make(map[string]bool, len(mcptools.ToolNames))
	list = strings.TrimSpace(list)
	if list == "" || list == "all" {
		for _, name := range mcptools.ToolNames {
			enabled[name] = true
		}
		return enabled, nil
	}
	for _, raw := range strings.Split(list, ",") {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if !mcptools.IsToolName(name) {
			return nil, fmt.Errorf("unknown tool %q in the allowlist; known tools: %s", name, strings.Join(mcptools.ToolNames, ", "))
		}
		enabled[name] = true
	}
	if len(enabled) == 0 {
		return nil, errors.New("the tool allowlist is empty")
	}
	return enabled, nil
}

func parseBool(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// checkTokenExpiry fails fast on an LFX token whose exp claim has passed, so the operator
// learns it at startup rather than from the first tool call. The claims are read without
// verification and decide nothing else: the service verifies the token. A value that is not
// a JWT (the local service with its mock principal accepts any token) passes.
func checkTokenExpiry(token string, now time.Time) error {
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err != nil {
		return nil
	}
	exp, err := claims.GetExpirationTime()
	if err != nil || exp == nil {
		return nil
	}
	if exp.Before(now) {
		return fmt.Errorf("the LFX token expired at %s; refresh it with `lfx auth token` and restart", exp.UTC().Format(time.RFC3339))
	}
	return nil
}

// newServer builds the MCP server with the enabled tools registered in mcptools.ToolNames
// order.
func newServer(enabled map[string]bool, logger *slog.Logger) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "campaign-mcp",
		Title:   "LFX campaign audience builder",
		Version: version,
	}, &mcp.ServerOptions{
		Logger: logger,
		Instructions: "Tools over the LFX campaign service's audience builder and email configuration for one project (pass its slug as project_id). " +
			"The audience tools are read-only except attach_audience_lists, which records lists as a brief's audience and may create standing lists in HubSpot; " +
			"it makes no request until confirm=true, so show its dry run to the operator and attach only on their explicit yes. " +
			"When the operator describes an email in plain words, call read_email_guidance first and follow it: approve_email_configuration " +
			"only on the operator's explicit yes, and stage_email_draft creates a HubSpot DRAFT. Nothing here sends or schedules an email.",
		// The SDK advertises the deprecated Logging capability when Capabilities is nil; this
		// server logs to stderr and implements none of it, so say so explicitly.
		Capabilities: &mcp.ServerCapabilities{},
	})
	for _, name := range mcptools.ToolNames {
		if enabled[name] {
			mcptools.Register(server, name)
		}
	}
	return server
}
