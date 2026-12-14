// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ab "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
)

func TestFriendlyAPIErrorMapsEveryGeneratedErrorType(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"bad request", &ab.BadRequestError{Code: "400", Message: "q is required"}, "op: invalid request: q is required"},
		{"unauthorized", &ab.UnauthorizedError{Code: "401", Message: "expired"}, "op: the configured LFX token was not accepted; refresh it (`lfx auth token`) and restart campaign-mcp"},
		{"forbidden", &briefs.ForbiddenError{Code: "403", Message: "nope"}, "op: access denied: you need campaign_manager on this project"},
		{"not found", &ab.NotFoundError{Code: "404", Message: "no such list"}, "op: not found: no such list"},
		{"conflict", &ab.ConflictError{Code: "409", Message: "name taken"}, "op: conflict: name taken. Do not retry blindly; a list holding a standing name cannot be reused, inspect it in HubSpot"},
		{"too large", &ab.PayloadTooLargeError{Code: "413", Message: "too many ids"}, "op: the request is too large: too many ids"},
		{"internal", &ab.InternalServerError{Code: "500", Message: "boom"}, "op: the service reported an internal error"},
		{"compose partial", &ab.AudienceComposePartialError{Code: "500", Message: "half done"}, "op: the service reported an internal error"},
		// A 503 keeps the service's message: it names the remedy, and attach's 503s differ in
		// whether a retry is safe.
		{"unavailable", &ab.ConnServiceUnavailableError{Code: "503", Message: "the lists were verified but the audience could not be saved; it is safe to retry"}, "op: service unavailable: the lists were verified but the audience could not be saved; it is safe to retry"},
		{"unavailable without a message", &ab.ConnServiceUnavailableError{Code: "503"}, "op: service unavailable (HubSpot is not configured for this project, or an upstream is down); retry later"},
		{"briefs not found", &briefs.NotFoundError{Code: "404", Message: "brief not found"}, "op: not found: brief not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, friendlyAPIError("op", "svc.example", 0, tc.err))
		})
	}
}

func TestFriendlyAPIErrorFallsBackToTheRecordedStatus(t *testing.T) {
	untyped := errors.New("invalid response: 403 Forbidden")
	assert.Equal(t, "op: access denied: you need campaign_manager on this project", friendlyAPIError("op", "h", 403, untyped))
	assert.Equal(t, "op: the gateway could not reach the campaign service (HTTP 502); retry later", friendlyAPIError("op", "h", 502, untyped))
	assert.Equal(t, "op: the service answered HTTP 418", friendlyAPIError("op", "h", 418, untyped))
}

func TestFriendlyAPIErrorNeverEchoesATransportError(t *testing.T) {
	secret := errors.New("Get \"http://h/projects/tlf/audience-builder/lists/search?q=secret\": dial tcp: connection refused")
	dial := &net.OpError{Op: "dial", Net: "tcp", Err: secret}
	got := friendlyAPIError("op", "svc.example", 0, dial)
	assert.Equal(t, "op: campaign service unreachable at svc.example: connection refused", got)
	assert.NotContains(t, got, "secret")

	assert.Equal(t, "op: campaign service unreachable at svc.example: timeout", friendlyAPIError("op", "svc.example", 0, context.DeadlineExceeded))
	assert.Equal(t, "op: campaign service unreachable at svc.example: connection failed", friendlyAPIError("op", "svc.example", 0, secret))
}

func TestUpstreamStatusUnknownGoaNameUsesRecordedStatus(t *testing.T) {
	// A typed error this package does not list maps by the status the doer saw.
	status, name, msg := upstreamStatus(428, &briefs.PreconditionRequiredError{Code: "428", Message: "If-Match"})
	assert.Equal(t, 428, status)
	assert.Equal(t, "PreconditionRequired", name)
	assert.Equal(t, "If-Match", msg)
}

func TestRegistrantsEditionOK(t *testing.T) {
	cases := map[string]bool{
		"Open Source Summit Japan 2026":        true,
		"KubeCon + CloudNativeCon Europe 2027": true,
		"Summit 1999":                          true,
		"2026":                                 false,
		"KubeCon":                              false,
		"Event 20261":                          false,
		"Event 12026":                          false,
		"Summit 1899":                          false,
		"":                                     false,
	}
	for edition, want := range cases {
		assert.Equal(t, want, registrantsEditionOK(edition), edition)
	}
}

func TestCallTimeoutIsCappedByTheConfiguredTimeout(t *testing.T) {
	assert.Equal(t, 120*time.Second, callTimeout(toolDiscoverAudienceLists))
	assert.Equal(t, DefaultTimeout, callTimeout(toolAttachAudienceLists), "attach gets the whole ceiling: its work grows with the editions")
	assert.Equal(t, 60*time.Second, callTimeout(toolPreviewAudienceCount))
	assert.Equal(t, 30*time.Second, callTimeout(toolFindBrief))

	c := &Clients{timeout: 10 * time.Millisecond, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	k := c.start(context.Background(), toolDiscoverAudienceLists, "tlf")
	defer k.done()
	deadline, ok := k.ctx.Deadline()
	require.True(t, ok)
	assert.LessOrEqual(t, time.Until(deadline), 10*time.Millisecond)
}

func TestParseOrigin(t *testing.T) {
	scheme, host, err := parseOrigin("https://api.lfx.dev")
	require.NoError(t, err)
	assert.Equal(t, "https", scheme)
	assert.Equal(t, "api.lfx.dev", host)

	_, host, err = parseOrigin("http://localhost:8080/")
	require.NoError(t, err)
	assert.Equal(t, "localhost:8080", host)

	for _, bad := range []string{"", "localhost:8080", "ftp://x", "https://api.lfx.dev/projects", "https://u:p@api.lfx.dev", "https://api.lfx.dev?x=1"} {
		_, _, err := parseOrigin(bad)
		assert.Error(t, err, bad)
	}
}

func TestNewClientsRequiresATokenAndABoundedTimeout(t *testing.T) {
	_, err := NewClients(Config{APIURL: "http://localhost:8080"}, nil)
	assert.ErrorContains(t, err, "LFX token is required")
	_, err = NewClients(Config{APIURL: "http://localhost:8080", LFXToken: "x", Timeout: MaxTimeout + time.Second}, nil)
	assert.ErrorContains(t, err, "at most")
	c, err := NewClients(Config{APIURL: "http://localhost:8080", LFXToken: "x"}, nil)
	require.NoError(t, err)
	assert.Equal(t, DefaultTimeout, c.timeout)
	assert.Equal(t, "localhost:8080", c.Host())
}

func TestRegisterRejectsUnknownNames(t *testing.T) {
	assert.False(t, IsToolName("send_email"))
	assert.False(t, Register(nil, "send_email"))
	for _, name := range ToolNames {
		assert.True(t, IsToolName(name), name)
	}
}

// TestFriendlyAPIErrorABodyThatNeverArrivedIsATransportFailure: headers arrived (200 recorded)
// but the body was cut off; that is not a version mismatch.
func TestFriendlyAPIErrorABodyThatNeverArrivedIsATransportFailure(t *testing.T) {
	got := friendlyAPIError("op", "h", 200, fmt.Errorf("decode: %w", io.ErrUnexpectedEOF))
	assert.Contains(t, got, "unreachable")
	assert.NotContains(t, got, "could not be decoded")
	assert.Contains(t, friendlyAPIError("op", "h", 200, errors.New("json: cannot unmarshal")), "could not be decoded",
		"a body that arrived and did not decode is still reported as such")
}

// TestStatusDoerResetsTheRecordedStatus: one call can make several requests on one status
// pointer; a request that gets no response must leave 0, not the previous request's status.
func TestStatusDoerResetsTheRecordedStatus(t *testing.T) {
	ctx, status := withStatus(context.Background())
	*status = http.StatusOK // the previous request's answer
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:9/unreachable", nil)
	require.NoError(t, err)
	d := &statusDoer{inner: &http.Client{Timeout: time.Second}}
	resp, derr := d.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, derr)
	assert.Equal(t, 0, *status)
}

// TestParseOriginNeverEchoesTheInput: url.Parse errors quote the URL, and an origin with user
// info would print its password into the MCP client's logs.
func TestParseOriginNeverEchoesTheInput(t *testing.T) {
	// Built at run time so the source holds no credential-shaped literal for secret scanners.
	origin := "https://" + "operator" + ":" + "SECRET" + "@api.example.org:bad"
	_, _, err := parseOrigin(origin)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "SECRET")
	assert.NotContains(t, err.Error(), "operator")
}
