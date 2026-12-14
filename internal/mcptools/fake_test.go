// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

const testToken = "test-token"

// fakeRequest is one request the fake service saw.
type fakeRequest struct {
	Method string
	Path   string
	Query  url.Values
	Body   []byte
}

// fakeService is an httptest.Server standing in for the campaign service behind the
// gateway. Routes are keyed "METHOD /path"; every request must carry the test bearer token.
type fakeService struct {
	t      *testing.T
	srv    *httptest.Server
	routes map[string]http.HandlerFunc

	mu       sync.Mutex
	requests []fakeRequest
}

func newFakeService(t *testing.T, routes map[string]http.HandlerFunc) *fakeService {
	t.Helper()
	f := &fakeService{t: t, routes: routes}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeService) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, fakeRequest{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Body: body})
	f.mu.Unlock()

	if got := r.Header.Get("Authorization"); got != "Bearer "+testToken {
		f.t.Errorf("Authorization = %q, want %q", got, "Bearer "+testToken)
		writeGoaError(w, http.StatusUnauthorized, "token rejected")
		return
	}
	h, ok := f.routes[r.Method+" "+r.URL.Path]
	if !ok {
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		writeGoaError(w, http.StatusNotFound, "no such route in the fake")
		return
	}
	h(w, r)
}

// install builds Clients bound to the fake and installs them for the handlers.
func (f *fakeService) install(timeout time.Duration) *Clients {
	f.t.Helper()
	c, err := NewClients(Config{APIURL: f.srv.URL, LFXToken: testToken, Timeout: timeout}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(f.t, err)
	SetClients(c)
	f.t.Cleanup(func() { SetClients(nil) })
	return c
}

func (f *fakeService) calls() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRequest(nil), f.requests...)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeGoaError writes the {code, message} body every generated error type decodes.
func writeGoaError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"code": http.StatusText(status), "message": msg})
}

// textOf returns the single text block of a tool result.
func textOf(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	require.NotNil(t, res)
	require.Len(t, res.Content, 1)
	tc, ok := res.Content[0].(*mcp.TextContent)
	require.True(t, ok, "content is %T", res.Content[0])
	return tc.Text
}

// indented is what jsonResult renders for v.
func indented(t *testing.T, v any) string {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	require.NoError(t, err)
	return string(b)
}

// Canned bodies shaped like gen/http/.../client/types.go response bodies.

var eventsBody = map[string]any{
	"events": []map[string]any{{
		"id": "osjp", "name": "Open Source Summit Japan", "url": "https://events.linuxfoundation.org/open-source-summit-japan/",
		"start_date": "2026-12-08", "end_date": "2026-12-10", "city": "Tokyo", "country": "Japan", "virtual": false,
	}},
	"stale": false,
}

var searchBody = map[string]any{
	"lists": []map[string]any{
		{"list_id": "101", "name": "TLF Newsletter", "size": 1200, "hubspot_url": "https://app.hubspot.com/contacts/1/lists/101"},
		{"list_id": "102", "name": "TLF Newsletter Archive", "hubspot_url": "https://app.hubspot.com/contacts/1/lists/102"},
	},
}

func suppressionRow(key, id, name, category string, size *int64, willCreate *bool) map[string]any {
	row := map[string]any{"key": key, "label": name, "list_id": id, "name": name, "category": category, "hubspot_url": "https://app.hubspot.com/contacts/1/lists/" + id}
	if size != nil {
		row["size"] = *size
	}
	if willCreate != nil {
		row["will_create"] = *willCreate
	}
	return row
}

func int64Ptr(n int64) *int64 { return &n }
