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
		// #1173: a refusal that lists no field still says which create fields its message is about,
		// by our own names, and nothing else from it.
		{"message naming known fields", `{"error":{"code":400,"message":"Start time and bid_type 's3cret' cannot be set, see https://e.example/?token=s3cret"}}`,
			"reddit error code 400; message mentions: bid_type, start_time"},
		{"message that is not a string costs only itself", `{"error":{"code":400,"message":{"text":"start_time"},"fields":[{"field":"end_time"}]}}`,
			"reddit error code 400; refused fields: end_time"},
		{"message that is not a string, no fields", `{"error":{"code":400,"message":["start_time"]}}`, "reddit error code 400"},
		{"fields win over the message", `{"error":{"code":400,"message":"start_time is wrong","fields":[{"field":"end_time"}]}}`,
			"reddit error code 400; refused fields: end_time"},
		{"request material where a field name belongs", `{"error":{"fields":[{"field":"https://e.example/?token=s3cret"},{"field":"a b"}]}}`, ""},
		{"request material where the code belongs", `{"error":{"code":"s3cret token=9f8a7b"}}`, ""},
		{"null code", `{"error":{"code":null,"fields":[{"field":"x"}]}}`, "refused fields: x"},
		{"boolean code", `{"error":{"code":true}}`, ""},
		{"not the envelope", `<html>bad gateway</html>`, ""},
		{"empty error", `{"error":{}}`, ""},
		// #794: an enum field's message says why; any other field's message, and any piece of an enum
		// field's message shaped like request material, is still left out.
		{"enum field message kept", `{"error":{"code":400,"fields":[{"field":"optimization_goal","message":"SIGN_UP is not supported for CBO campaigns"}]}}`,
			"reddit error code 400; refused fields: optimization_goal; optimization_goal: SIGN_UP is not supported for CBO campaigns"},
		{"non-enum field message dropped", `{"error":{"fields":[{"field":"click_url","message":"bad value s3cret-token"}]}}`,
			"refused fields: click_url"},
		{"enum field message reduced to its words", `{"error":{"fields":[{"field":"objective","message":"see https://e.example/s3cret"},{"field":"bid_strategy","message":"value 'X' invalid"}]}}`,
			"refused fields: objective, bid_strategy; objective: see ...; bid_strategy: value X invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := safeErrorReason(tc.body); got != tc.want {
				t.Errorf("safeErrorReason(%s) = %q, want %q", tc.body, got, tc.want)
			}
		})
	}

	// #794: one quote or bracket no longer drops the whole message; what is not a plain word does not
	// pass, and is marked.
	for _, tc := range []struct{ name, message, want string }{
		{"plain message untouched", "SIGN_UP is not supported for CBO campaigns.", "SIGN_UP is not supported for CBO campaigns."},
		{"quotes and brackets", `"SIGN_UP" can't be used (pixel hasn’t fired it); use ['PURCHASE', 'LEAD'].`,
			"SIGN_UP cant be used pixel hasnt fired it use PURCHASE LEAD"},
		{"url, id and address dropped", `Goal 'SIGN_UP' for t2_gv9wtbfa: see https://e.example/s3cret or a@e.example now`,
			"Goal SIGN_UP for ... see ... or ... now"},
		{"key and value apart", `Goal 'SIGN_UP' refused, token = "hunter"`, ""},
		{"json object", `Goal refused: {"token": "hunter"}`, ""},
		{"nothing readable", `'t2_gv9wtbfa' (400)`, ""},
		{"empty", "  ", ""},
		{"list without spaces", `Use one of ['PURCHASE','LEAD',"ADD_TO_CART"]`, "Use one of PURCHASE LEAD ADD_TO_CART"},
		{"id in a list without spaces", `Use ['PURCHASE','t2_gv9wtbfa','LEAD']`, "Use PURCHASE ... LEAD"},
		{"url and address holding list separators", `Use 'LEAD' see https://e.example/a,hunter or b,hunter@e.example`, "Use LEAD see ... or ..."},
		{"question mark", `Is 'SIGN_UP' allowed?`, "Is SIGN_UP allowed"},
		{"longest message that fits", `'` + strings.Repeat("a", redditErrorMessageMaxLen) + `'`, strings.Repeat("a", redditErrorMessageMaxLen)},
	} {
		if got := enumFieldMessage(tc.message); got != tc.want {
			t.Errorf("%s: enumFieldMessage(%q) = %q, want %q", tc.name, tc.message, got, tc.want)
		}
	}
	cut := enumFieldMessage(strings.Repeat("'word' ", 60))
	if len(cut) > redditErrorMessageMaxLen || !strings.HasSuffix(cut, "word "+redditErrorOmitted) || !redditErrorMessageRe.MatchString(cut) {
		t.Errorf("long quoted message = %q (%d chars), want whole words within %d and a closing marker", cut, len(cut), redditErrorMessageMaxLen)
	}

	// #794: redditErrorMessageRe's 160-character bound: one word of exactly 160 is kept, 161 dropped.
	for n, kept := range map[int]bool{160: true, 161: false} {
		msg := strings.Repeat("a", n)
		b, _ := json.Marshal(map[string]any{"error": map[string]any{"fields": []map[string]string{{"field": "objective", "message": msg}}}})
		want := "refused fields: objective"
		if kept {
			want += "; objective: " + msg
		}
		if got := safeErrorReason(string(b)); got != want {
			t.Errorf("%d-character objective message: got %q, want %q", n, got, want)
		}
	}

	// #794: enum-field messages stop before the reason outgrows what domain.UpstreamReason
	// admits, so the code and the field names still reach the job error.
	long := strings.Repeat("word ", 31) + "end"
	var enum []map[string]string
	for _, f := range []string{"objective", "optimization_goal", "bid_strategy", "bid_type", "goal_type"} {
		enum = append(enum, map[string]string{"field": f, "message": long})
	}
	enumBody, _ := json.Marshal(map[string]any{"error": map[string]any{"code": 400, "fields": enum}})
	r := safeErrorReason(string(enumBody))
	if len(r) > redditErrorReasonMaxLen || !strings.Contains(r, "optimization_goal: word") {
		t.Errorf("five long enum messages: reason is %d chars, want at most %d with the first messages kept: %q", len(r), redditErrorReasonMaxLen, r)
	}
	if got, ok := domain.UpstreamReason(&apiError{StatusCode: 400, Reason: r}); !ok || !strings.Contains(got, "refused fields: objective, optimization_goal, bid_strategy, bid_type, goal_type") {
		t.Errorf("domain.UpstreamReason = %q, %v; want the reason with every field name", got, ok)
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
