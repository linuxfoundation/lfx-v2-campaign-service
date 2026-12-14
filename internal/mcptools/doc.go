// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package mcptools implements the MCP tools served by cmd/campaign-mcp: thin, schema-driven
// wrappers over the campaign service's audience-builder and brief endpoints, called over HTTP
// with the operator's own LFX bearer token.
//
// The package holds no HubSpot credential and opens no database. Every tool is a plain HTTP
// client of the service through the gateway (or of a local service with the mock principal),
// so Heimdall and OpenFGA are neither bypassed nor re-implemented here.
//
// Handler contract: every tool is a typed handler
// `func(ctx, *mcp.CallToolRequest, XArgs) (*mcp.CallToolResult, XResult, error)`. A success
// returns one TextContent block of indented JSON plus the same value as structured output. A
// failure returns a tool result with IsError set and a message from friendlyAPIError, never a
// Go error: the SDK would otherwise hide the mapped message behind a generic one.
//
// Output structs are package-level with json tags, because the generated Goa types carry
// none. Optional numbers are pointers; slices are always non-nil so the output schema's
// `array` type validates.
//
// The one write tool, attach_audience_lists, makes no request unless `confirm` is true; the
// default is a dry run that says what would be recorded and which standing lists may be
// created in the real portal.
package mcptools
