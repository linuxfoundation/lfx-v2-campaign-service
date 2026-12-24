// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// TestRequestHeaderLimit drives the server the service runs over a real connection: net/http
// enforces the header cap while parsing, so a test that calls the handler directly cannot see it.
func TestRequestHeaderLimit(t *testing.T) {
	var reached atomic.Int64
	srv := buildServer(&config.Config{}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))

	// The refusal cases below scale with the constant, so pin the budget itself here.
	if srv.MaxHeaderBytes != 64<<10 {
		t.Errorf("MaxHeaderBytes = %d, want 64 KiB", srv.MaxHeaderBytes)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	// The longest query the API bounds: 8 `match` values of 120 characters, each a
	// four-byte rune that percent-encodes to 12 bytes.
	longestQuery := url.Values{}
	for range 8 {
		longestQuery.Add("match", strings.Repeat("\U0001F600", 120))
	}

	tests := []struct {
		name        string
		query       string
		tokenBytes  int
		wantStatus  int
		wantReached int64
	}{
		{"large token and longest query pass", longestQuery.Encode(), 16 << 10, http.StatusNoContent, 1},
		// Well under net/http's 1 MiB default, so this fails if the field is dropped.
		{"oversized header is refused", "", 2 * constants.MaxRequestHeaderBytes, http.StatusRequestHeaderFieldsTooLarge, 0},
		{"oversized query is refused", "q=" + strings.Repeat("a", 2*constants.MaxRequestHeaderBytes), 0, http.StatusRequestHeaderFieldsTooLarge, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reached.Store(0)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String()+"/?"+tt.query, http.NoBody)
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			req.Header.Set("Authorization", "Bearer "+strings.Repeat("a", tt.tokenBytes))

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("do: %v", err)
			}
			_ = resp.Body.Close()

			if resp.StatusCode != tt.wantStatus {
				t.Errorf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if got := reached.Load(); got != tt.wantReached {
				t.Errorf("handler ran %d times, want %d", got, tt.wantReached)
			}
		})
	}
}
