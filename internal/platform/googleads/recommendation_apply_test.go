// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const testRecName = "customers/1234567890/recommendations/r1"

// recChangeServer answers a search with searchBody and an apply or dismiss with (code, body),
// recording each call.
func recChangeServer(t *testing.T, searchBody string, code int, body string) (*httptest.Server, func() []string) {
	t.Helper()
	var (
		mu    sync.Mutex
		calls []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if writeAccountsToken(w, r) {
			return
		}
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "googleAds:search") {
			mu.Lock()
			calls = append(calls, "search "+string(raw))
			mu.Unlock()
			_, _ = io.WriteString(w, searchBody)
			return
		}
		mu.Lock()
		calls = append(calls, r.URL.Path+" "+string(raw))
		mu.Unlock()
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), calls...) }
}

func recDetailBody(campaign, adGroup string) string {
	b, _ := json.Marshal(map[string]any{"results": []any{map[string]any{"recommendation": map[string]any{
		"resourceName": testRecName, "type": "KEYWORD", "campaign": campaign, "adGroup": adGroup,
		"keywordRecommendation": map[string]any{"keyword": map[string]any{"text": "ebpf", "matchType": "EXACT"}},
	}}}})
	return string(b)
}

func TestGetRecommendation_ReadsOneByResourceName(t *testing.T) {
	srv, calls := recChangeServer(t, recDetailBody("customers/1234567890/campaigns/555", "customers/1234567890/adGroups/11"), 200, "")
	got, err := newAccountsTestClient(t, srv).GetRecommendation(context.Background(), "555", testRecName)
	if err != nil {
		t.Fatalf("GetRecommendation: %v", err)
	}
	if got.Type != "KEYWORD" || got.AdGroupID != "11" || got.KeywordText != "ebpf" || got.KeywordMatchType != "EXACT" || got.Dismissed {
		t.Fatalf("got %+v", got)
	}
	want := `"SELECT recommendation.resource_name, recommendation.type, recommendation.campaign, recommendation.ad_group, ` +
		`recommendation.dismissed, recommendation.keyword_recommendation FROM recommendation WHERE recommendation.resource_name = '` + testRecName + `'"`
	if c := calls(); len(c) != 1 || !strings.Contains(c[0], want) {
		t.Errorf("calls = %q", c)
	}
}

func TestGetRecommendation_RefusesUntrustedRows(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"another campaign", recDetailBody("customers/1234567890/campaigns/999", ""), "outside the requested campaign scope"},
		{"another customer's campaign", recDetailBody("customers/9999999999/campaigns/555", ""), "cannot be proven"},
		{"another customer's ad group", recDetailBody("customers/1234567890/campaigns/555", "customers/9999999999/adGroups/11"), "not one of this customer's"},
		{"another recommendation", strings.Replace(recDetailBody("customers/1234567890/campaigns/555", ""), "/r1", "/r2", 1), "not the recommendation asked for"},
		{"two rows", `{"results":[{},{}]}`, "at most 1 row"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := recChangeServer(t, tc.body, 200, "")
			_, err := newAccountsTestClient(t, srv).GetRecommendation(context.Background(), "555", testRecName)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	srv, calls := recChangeServer(t, `{"results":[]}`, 200, "")
	if got, err := newAccountsTestClient(t, srv).GetRecommendation(context.Background(), "555", testRecName); got != nil || err != nil {
		t.Fatalf("absent: got %+v, %v; want nil, nil", got, err)
	}
	if _, err := newAccountsTestClient(t, srv).GetRecommendation(context.Background(), "555", "customers/1234567890/recommendations/x' OR '1'='1"); err == nil {
		t.Fatal("an injected resource name was read")
	}
	if n := len(calls()); n != 1 {
		t.Errorf("searches = %d, want only the absent read", n)
	}
}

func TestRecommendationChange_Outcomes(t *testing.T) {
	ok := `{"results":[{"resourceName":"` + testRecName + `"}]}`
	for _, tc := range []struct {
		name        string
		code        int
		body        string
		unconfirmed bool
		refused     bool
	}{
		{"applied", 200, ok, false, false},
		{"result names another", 200, `{"results":[{"resourceName":"customers/1234567890/recommendations/r2"}]}`, true, false},
		{"no result", 200, `{"results":[]}`, true, false},
		{"duplicate key", 200, `{"results":[{"resourceName":"a","resourceName":"` + testRecName + `"}]}`, true, false},
		{"400", 400, `{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"errors":[{"errorCode":{"recommendationError":"RECOMMENDATION_ALREADY_APPLIED"}}]}]}}`, false, true},
		{"500", 500, `{"error":{"code":500,"status":"INTERNAL"}}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, calls := recChangeServer(t, "", tc.code, tc.body)
			c := newAccountsTestClient(t, srv)
			for _, send := range []func() error{
				func() error {
					return c.ApplyKeywordRecommendation(context.Background(), "555", testRecName, "11", MatchTypePhrase)
				},
				func() error { return c.DismissRecommendation(context.Background(), "555", testRecName) },
			} {
				err := send()
				if tc.unconfirmed != IsOutcomeUnconfirmed(err) || tc.refused != errors.Is(err, ErrRecommendationRefused) ||
					(!tc.unconfirmed && !tc.refused && err != nil) {
					t.Errorf("err = %v; want unconfirmed=%v refused=%v", err, tc.unconfirmed, tc.refused)
				}
			}
			// Sent once each: never retried.
			if n := len(calls()); n != 2 {
				t.Errorf("calls = %d, want 2", n)
			}
		})
	}
}

func TestRecommendationChange_RefusesBeforeSending(t *testing.T) {
	srv, calls := recChangeServer(t, "", 200, "")
	c := newAccountsTestClient(t, srv)
	for _, err := range []error{
		c.ApplyKeywordRecommendation(context.Background(), "555", "customers/9999999999/recommendations/r1", "11", MatchTypeExact),
		c.ApplyKeywordRecommendation(context.Background(), "555", testRecName, "011", MatchTypeExact),
		c.ApplyKeywordRecommendation(context.Background(), "555", testRecName, "11", "BROAD_MODIFIED"),
		c.DismissRecommendation(context.Background(), "555", "customers/1234567890/recommendations/"),
	} {
		var na interface{ NotAttempted() bool }
		if !errors.As(err, &na) || !na.NotAttempted() {
			t.Errorf("err = %v, want NotAttempted", err)
		}
	}
	if n := len(calls()); n != 0 {
		t.Errorf("calls = %d, want 0", n)
	}
}

// A keyword's own bid is inert only under the automated strategies; MANUAL_CPC and anything this
// client does not name are not (#1098).
func TestKeywordBidIsInert(t *testing.T) {
	for typ, want := range map[string]bool{
		"TARGET_SPEND": true, "MAXIMIZE_CONVERSIONS": true, "TARGET_CPA": true, "MAXIMIZE_CONVERSION_VALUE": true, "TARGET_ROAS": true,
		"MANUAL_CPC": false, "MANUAL_CPM": false, "TARGET_IMPRESSION_SHARE": false, "": false,
	} {
		if got := KeywordBidIsInert(typ); got != want {
			t.Errorf("KeywordBidIsInert(%q) = %v, want %v", typ, got, want)
		}
	}
}
