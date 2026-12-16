// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Tool names, in the order tools/list reports them.
const (
	toolListUpcomingEvents      = "list_upcoming_events"
	toolListAudienceLists       = "list_audience_lists"
	toolDiscoverAudienceLists   = "discover_audience_lists"
	toolGetAudienceSuppressions = "get_audience_suppressions"
	toolGetEventRegistrants     = "get_event_registrants"
	toolDescribeAudienceLists   = "describe_audience_lists"
	toolPreviewAudienceCount    = "preview_audience_count"
	toolFindBrief               = "find_brief"
	toolAttachAudienceLists     = "attach_audience_lists"

	// The natural-language email tools (Phase B, email_config.go).
	toolReadEmailGuidance   = "read_email_guidance"
	toolGenerateEmailCopy   = "generate_email_copy"
	toolGetEmailConfig      = "get_email_configuration"
	toolResolveEmailConfig  = "resolve_email_configuration"
	toolValidateEmailConfig = "validate_email_configuration"
	toolApproveEmailConfig  = "approve_email_configuration"
	toolStageEmailDraft     = "stage_email_draft"
)

// ToolNames lists every tool this package can register, in tools/list order. It is the
// default allowlist of cmd/campaign-mcp.
var ToolNames = []string{
	toolListUpcomingEvents,
	toolListAudienceLists,
	toolDiscoverAudienceLists,
	toolGetAudienceSuppressions,
	toolGetEventRegistrants,
	toolDescribeAudienceLists,
	toolPreviewAudienceCount,
	toolFindBrief,
	toolAttachAudienceLists,
	toolReadEmailGuidance,
	toolGenerateEmailCopy,
	toolGetEmailConfig,
	toolResolveEmailConfig,
	toolValidateEmailConfig,
	toolApproveEmailConfig,
	toolStageEmailDraft,
}

var registrars = map[string]func(*mcp.Server){
	toolListUpcomingEvents:      RegisterListUpcomingEvents,
	toolListAudienceLists:       RegisterListAudienceLists,
	toolDiscoverAudienceLists:   RegisterDiscoverAudienceLists,
	toolGetAudienceSuppressions: RegisterGetAudienceSuppressions,
	toolGetEventRegistrants:     RegisterGetEventRegistrants,
	toolDescribeAudienceLists:   RegisterDescribeAudienceLists,
	toolPreviewAudienceCount:    RegisterPreviewAudienceCount,
	toolFindBrief:               RegisterFindBrief,
	toolAttachAudienceLists:     RegisterAttachAudienceLists,
	toolReadEmailGuidance:       RegisterReadEmailGuidance,
	toolGenerateEmailCopy:       RegisterGenerateEmailCopy,
	toolGetEmailConfig:          RegisterGetEmailConfiguration,
	toolResolveEmailConfig:      RegisterResolveEmailConfiguration,
	toolValidateEmailConfig:     RegisterValidateEmailConfiguration,
	toolApproveEmailConfig:      RegisterApproveEmailConfiguration,
	toolStageEmailDraft:         RegisterStageEmailDraft,
}

// Register adds the named tool to server. It reports false for a name this package does not
// know, so the caller can reject an allowlist typo before serving.
func Register(server *mcp.Server, name string) bool {
	reg, ok := registrars[name]
	if !ok {
		return false
	}
	reg(server)
	return true
}

// IsToolName reports whether name is one of ToolNames.
func IsToolName(name string) bool {
	_, ok := registrars[name]
	return ok
}

func boolPtr(b bool) *bool { return &b }

// toolError is a tool result the caller sees as a failure, with msg as its only content.
func toolError(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: msg}},
	}
}

// jsonResult renders v as one indented-JSON text block. The SDK adds the structured copy
// from the handler's typed output.
func jsonResult(v any) *mcp.CallToolResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return toolError("failed to encode the result: " + err.Error())
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}
}

// clientsOrError returns the installed clients, or the error result every handler answers
// with when cmd/campaign-mcp has not installed any.
func clientsOrError() (*Clients, *mcp.CallToolResult) {
	c := current()
	if c == nil {
		return nil, toolError("campaign-mcp is not configured: no campaign service clients are installed")
	}
	return c, nil
}

// requireProjectID trims and validates the project_id argument shared by every tool.
func requireProjectID(projectID string) (string, *mcp.CallToolResult) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return "", toolError("invalid request: project_id is required (the project slug, for example \"tlf\")")
	}
	return projectID, nil
}

// goaError is what every generated typed error satisfies.
type goaError interface {
	error
	GoaErrorName() string
}

// goaStatus maps a generated error name to the HTTP status it is defined for.
var goaStatus = map[string]int{
	"BadRequest":           http.StatusBadRequest,
	"Unauthorized":         http.StatusUnauthorized,
	"Forbidden":            http.StatusForbidden,
	"NotFound":             http.StatusNotFound,
	"Conflict":             http.StatusConflict,
	"PreconditionFailed":   http.StatusPreconditionFailed,
	"PayloadTooLarge":      http.StatusRequestEntityTooLarge,
	"PreconditionRequired": http.StatusPreconditionRequired,
	"InternalServerError":  http.StatusInternalServerError,
	"ComposePartial":       http.StatusInternalServerError,
	"ServiceUnavailable":   http.StatusServiceUnavailable,
}

// upstreamStatus classifies err: a generated typed error by its name, anything else by the
// status statusDoer recorded (0 = the request never got an HTTP answer). name and message
// are empty unless the error is a typed one.
func upstreamStatus(recorded int, err error) (status int, name, message string) {
	var ge goaError
	if errors.As(err, &ge) {
		name = ge.GoaErrorName()
		message = goaMessage(ge)
		if s, ok := goaStatus[name]; ok {
			return s, name, message
		}
		if recorded != 0 {
			return recorded, name, message
		}
		return http.StatusInternalServerError, name, message
	}
	return recorded, "", ""
}

// goaMessage reads the Message field every generated error type carries.
func goaMessage(err error) string {
	v := reflect.ValueOf(err)
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return ""
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return ""
	}
	f := v.FieldByName("Message")
	if !f.IsValid() || f.Kind() != reflect.String {
		return ""
	}
	return f.String()
}

// friendlyAPIError turns a client error into the sentence the operator reads. op names
// what was attempted ("failed to list upcoming events"). The service's own message is quoted
// where it helps; a transport error never is, because it can carry the URL and query.
func friendlyAPIError(op, host string, recorded int, err error) string {
	status, _, msg := upstreamStatus(recorded, err)
	if status != 0 && isTransportFailure(err) {
		// Headers arrived (a status was recorded) but the body never did: the connection dropped
		// or the deadline passed mid-read. That is a transport failure, not an answer that could
		// not be decoded, and reporting a version mismatch would send the operator the wrong way.
		status = 0
	}
	withMsg := func(lead string) string {
		if msg == "" {
			return lead
		}
		return lead + ": " + msg
	}
	switch status {
	case http.StatusBadRequest:
		return op + ": " + withMsg("invalid request")
	case http.StatusUnauthorized:
		return op + ": the configured LFX token was not accepted; refresh it (`lfx auth token`) and restart campaign-mcp"
	case http.StatusForbidden:
		return op + ": access denied: you need campaign_manager on this project"
	case http.StatusNotFound:
		return op + ": " + withMsg("not found")
	case http.StatusConflict:
		return op + ": " + withMsg("conflict") + ". Do not retry blindly; a list holding a standing name cannot be reused, inspect it in HubSpot"
	case http.StatusRequestEntityTooLarge:
		return op + ": " + withMsg("the request is too large")
	case http.StatusInternalServerError:
		return op + ": the service reported an internal error"
	case http.StatusBadGateway, http.StatusGatewayTimeout:
		return fmt.Sprintf("%s: the gateway could not reach the campaign service (HTTP %d); retry later", op, status)
	case http.StatusServiceUnavailable:
		// The service's own message names the remedy (some 503s are safe to retry, some are not),
		// so it is kept; the generic diagnosis is only for a 503 that carries none.
		if msg != "" {
			return withMsg(op + ": service unavailable")
		}
		return op + ": service unavailable (HubSpot is not configured for this project, or an upstream is down); retry later"
	case 0:
		return fmt.Sprintf("%s: campaign service unreachable at %s: %s", op, host, transportReason(err))
	case http.StatusOK, http.StatusCreated, http.StatusAccepted, http.StatusNoContent:
		return fmt.Sprintf("%s: the service answered HTTP %d but the response could not be decoded; the client and service versions may differ", op, status)
	default:
		return fmt.Sprintf("%s: the service answered HTTP %d", op, status)
	}
}

// isTransportFailure reports whether err is a connection or deadline failure rather than an
// answer: an untyped error a deadline, a cancellation, a network error or a truncated body
// explains. A generated typed error is never one: it IS the service's answer.
func isTransportFailure(err error) bool {
	var ge goaError
	if errors.As(err, &ge) {
		return false
	}
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &netErr)
}

// transportReason classifies an error that produced no HTTP answer without echoing it.
func transportReason(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "the call was cancelled"
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return "connection refused"
	}
	return "connection failed"
}

// callTimeout is the per-tool deadline. Discovery reads the event page and classifies the
// portal's lists; preview and describe fan out to HubSpot; attach may create two lists.
func callTimeout(tool string) time.Duration {
	switch tool {
	case toolDiscoverAudienceLists:
		return 120 * time.Second
	case toolPreviewAudienceCount, toolDescribeAudienceLists:
		return 60 * time.Second
	case toolAttachAudienceLists:
		// The whole ceiling: one attach can find or create a registrants list per edition
		// named, so its work grows with the editions. A timeout is reported as unconfirmed.
		return DefaultTimeout
	case toolResolveEmailConfig, toolValidateEmailConfig:
		// Each reads the template, the lists and the standard suppressions from HubSpot.
		return 60 * time.Second
	case toolGenerateEmailCopy:
		return 120 * time.Second // a model call
	case toolStageEmailDraft:
		// The attach, the job start, and up to stageJobPollLimit waiting for the draft.
		return 150 * time.Second
	default:
		return 30 * time.Second
	}
}

// call is one tool invocation: its deadline, the recorded HTTP status, and the two log
// lines logging-conventions.md asks for (one INFO per call; ERROR with the mapped status and
// the Goa error name only). It never logs the token, a body, a query, an event URL, an
// inclusion summary, brief contents or list names.
type call struct {
	ctx       context.Context
	cancel    context.CancelFunc
	status    *int
	tool      string
	projectID string
	started   time.Time
	clients   *Clients
}

func (c *Clients) start(ctx context.Context, tool, projectID string) *call {
	d := callTimeout(tool)
	if d > c.timeout {
		d = c.timeout
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	ctx, status := withStatus(ctx)
	return &call{ctx: ctx, cancel: cancel, status: status, tool: tool, projectID: projectID, started: time.Now(), clients: c}
}

func (k *call) done() { k.cancel() }

func (k *call) elapsedMS() int64 { return time.Since(k.started).Milliseconds() }

// ok logs the INFO line for a successful call; attrs are the result counts.
func (k *call) ok(attrs ...any) {
	args := append([]any{"tool", k.tool, "project_id", k.projectID, "status", *k.status, "elapsed_ms", k.elapsedMS()}, attrs...)
	k.clients.logger.Info("campaign-mcp tool call", args...)
}

// fail logs the ERROR line and returns the error result the caller sees.
func (k *call) fail(op string, err error) *mcp.CallToolResult {
	status, name, _ := upstreamStatus(*k.status, err)
	k.clients.logger.Error("campaign-mcp tool call failed",
		"tool", k.tool, "project_id", k.projectID, "status", status, "goa_error", name, "elapsed_ms", k.elapsedMS())
	return toolError(friendlyAPIError(op, k.clients.host, *k.status, err))
}

// editionYear matches a 19xx or 20xx year that is not part of a longer digit run.
var editionYear = regexp.MustCompile(`(?:^|[^0-9])(?:19|20)[0-9]{2}(?:[^0-9]|$)`)

// registrantsEditionOK is the service's audience.RegistrantsEditionOK rule, copied so this
// package never imports internal/audience (which would pull HubSpot and Postgres into the
// binary): an edition names an event (has a letter) and carries its year.
func registrantsEditionOK(edition string) bool {
	return strings.ContainsFunc(edition, unicode.IsLetter) && editionYear.MatchString(edition)
}

// currentRegistrantsSuffix is what the service appends to an edition to name its standing
// registrants list. An edition too long for HubSpot is cut and tagged there; the dry-run
// preview here shows the plain form.
const currentRegistrantsSuffix = " - Current Registrants"

func currentRegistrantsName(edition string) string {
	return strings.TrimSpace(edition) + currentRegistrantsSuffix
}

// standingSuppressionPrefix is the service's name prefix for the project's standing
// standard suppression list.
const standingSuppressionPrefix = "LFX Standard Suppressions - "

func standingSuppressionName(projectID string) string {
	return standingSuppressionPrefix + strings.TrimSpace(projectID)
}

// ComposedList is a HubSpot list as the service reports one it composed or found.
type ComposedList struct {
	ListID     string `json:"list_id"`
	Name       string `json:"name"`
	HubspotURL string `json:"hubspot_url"`
	Size       *int64 `json:"size,omitempty"`
}
