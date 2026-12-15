// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// #703: the part of Reddit's error envelope that may leave the process is the code and the
// refused field names, each held to an identifier shape. Messages never do.
func TestSafeErrorReason(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"code and fields", `{"error":{"code":400,"message":"Bad request","fields":[{"field":"bid_strategy","message":"This field is required"}]}}`,
			"reddit error code 400; refused fields: bid_strategy; bid_strategy: This field is required"},
		{"string code", `{"error":{"code":"INVALID_ARGUMENT","fields":[{"field":"end_time"}]}}`,
			"reddit error code INVALID_ARGUMENT; refused fields: end_time"},
		{"fields only, deduplicated in body order", `{"error":{"fields":[{"field":"goal_value"},{"field":"end_time"},{"field":"goal_value"}]}}`,
			"refused fields: goal_value, end_time"},
		{"message only", `{"error":{"message":"bad destination_url s3cret-token-9f8a7b"}}`, ""},
		{"request material where a field name belongs", `{"error":{"fields":[{"field":"https://e.example/?token=s3cret"},{"field":"a b"}]}}`, ""},
		{"request material where the code belongs", `{"error":{"code":"s3cret token=9f8a7b"}}`, ""},
		{"null code", `{"error":{"code":null,"fields":[{"field":"x"}]}}`, "refused fields: x"},
		{"boolean code", `{"error":{"code":true}}`, ""},
		{"not the envelope", `<html>bad gateway</html>`, ""},
		{"empty error", `{"error":{}}`, ""},
		// #794: an enum field's message says why; any other field's message, or one shaped like
		// request material, is still left out.
		{"enum field message kept", `{"error":{"code":400,"fields":[{"field":"optimization_goal","message":"SIGN_UP is not supported for CBO campaigns"}]}}`,
			"reddit error code 400; refused fields: optimization_goal; optimization_goal: SIGN_UP is not supported for CBO campaigns"},
		{"non-enum field message dropped", `{"error":{"fields":[{"field":"click_url","message":"bad value s3cret-token"}]}}`,
			"refused fields: click_url"},
		{"enum field message with request material dropped", `{"error":{"fields":[{"field":"objective","message":"see https://e.example/?token=s3cret"},{"field":"bid_strategy","message":"value 'X' invalid"}]}}`,
			"refused fields: objective, bid_strategy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := safeErrorReason(tc.body); got != tc.want {
				t.Errorf("safeErrorReason(%s) = %q, want %q", tc.body, got, tc.want)
			}
		})
	}

	var many []map[string]string
	for _, f := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"} {
		many = append(many, map[string]string{"field": f})
	}
	body, _ := json.Marshal(map[string]any{"error": map[string]any{"fields": many}})
	if got, want := safeErrorReason(string(body)), "refused fields: a, b, c, d, e, f, g, h"; got != want {
		t.Errorf("ten fields: got %q, want the first %d: %q", got, redditErrorMaxFields, want)
	}
}

// A refused request's error names Reddit's code and the refused fields, and still leaves the
// message (which here echoes a destination_url secret) out of everything a caller can print.
func TestRequest_4xxErrorCarriesTheSafeReason(t *testing.T) {
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":400,"message":"bad destination_url s3cret-token-9f8a7b","fields":[{"field":"goal_value","message":"s3cret-token-9f8a7b"}]}}`)
	}))
	defer apiSrv.Close()
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	defer tokenSrv.Close()

	c := NewClient(testCreds, testAccount, WithBaseURL(apiSrv.URL+"/api/v3"), WithTokenURL(tokenSrv.URL), WithNowFunc(fixedRedditClock()))
	_, err := c.request(context.Background(), http.MethodPost, "/ad_accounts/t2_acct/campaigns", map[string]any{"data": map[string]any{}})
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusBadRequest {
		t.Fatalf("err = %v, want an *apiError with status 400", err)
	}
	if got, want := err.Error(), "reddit API POST /ad_accounts/t2_acct/campaigns -> 400 (reddit error code 400; refused fields: goal_value)"; got != want {
		t.Errorf("err.Error() = %q, want %q", got, want)
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("err.Error() = %q leaks the response message", err.Error())
	}
	// The same reason reaches the async job message through the domain carrier.
	if got, ok := domain.UpstreamReason(err); !ok || got != "reddit error code 400; refused fields: goal_value" {
		t.Errorf("domain.UpstreamReason = %q, %v; want the safe reason", got, ok)
	}
}
