// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func adTextSearch() *AdText {
	return &AdText{Found: true, AdType: AdTypeResponsiveSearch,
		Headlines:    []AdTextLine{{Text: "H1"}, {Text: "H2"}, {Text: "H3"}},
		Descriptions: []AdTextLine{{Text: "D1"}, {Text: "D2"}}, Path1: "kubecon", Path2: "na"}
}

func sp(s string) *string { return &s }

func TestPlanAdTextChange_Rules(t *testing.T) {
	long := strings.Repeat("w", 31)
	cases := []struct {
		name    string
		current *AdText
		change  AdTextChange
		wantErr string
	}{
		{"nothing sent", adTextSearch(), AdTextChange{}, "names no field"},
		{"field the type lacks", adTextSearch(), AdTextChange{LongHeadline: sp("x")}, "has no long_headline"},
		{"headline too wide", adTextSearch(), AdTextChange{Headlines: []AdTextLine{{Text: long}, {Text: "b"}, {Text: "c"}}}, "display width"},
		{"duplicate headline", adTextSearch(), AdTextChange{Headlines: []AdTextLine{{Text: "a"}, {Text: "A"}, {Text: "c"}}}, "more than once"},
		{"pin of the wrong kind", adTextSearch(), AdTextChange{Descriptions: []AdTextLine{{Text: "a", PinnedField: "HEADLINE_1"}, {Text: "b"}}}, "cannot take"},
		// Clearing path1 while path2 stays would leave path2 alone.
		{"path2 left alone", adTextSearch(), AdTextChange{Path1: sp("")}, "without path1"},
		{"pin on display", &AdText{Found: true, AdType: AdTypeResponsiveDisplay}, AdTextChange{Headlines: []AdTextLine{{Text: "a", PinnedField: "HEADLINE_1"}}}, "only responsive search ads take pins"},
		{"empty long headline", &AdText{Found: true, AdType: AdTypeResponsiveDisplay}, AdTextChange{LongHeadline: sp(" ")}, "requires a long headline"},
		{"business name too wide", &AdText{Found: true, AdType: AdTypeDemandGenMultiAsset}, AdTextChange{BusinessName: sp(strings.Repeat("b", 26))}, "display width"},
		{"video ad", &AdText{Found: true, AdType: "DEMAND_GEN_VIDEO_RESPONSIVE_AD"}, AdTextChange{Headlines: []AdTextLine{{Text: "a"}}}, "does not change the text"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := PlanAdTextChange(tc.current, tc.change)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestPlanAdTextChange_ChangedFieldsOnly(t *testing.T) {
	plan, err := PlanAdTextChange(adTextSearch(), AdTextChange{
		Headlines:    []AdTextLine{{Text: "H1", PinnedField: "headline_1"}, {Text: "H2"}, {Text: "H3"}},
		Descriptions: []AdTextLine{{Text: "D1"}, {Text: "D2"}},
		Path1:        sp("kubecon"), Path2: sp(""),
	})
	if err != nil {
		t.Fatalf("PlanAdTextChange: %v", err)
	}
	// Adding a pin changes headlines; descriptions and path1 are as Google holds them.
	if got := strings.Join(plan.Changed(), ","); got != "headlines,path2" {
		t.Fatalf("changed = %q", got)
	}
	if w := plan.Want(); w.Headlines[0].PinnedField != PinHeadline1 || w.Path2 != "" {
		t.Fatalf("want = %+v", w)
	}
	after := plan.Want()
	if !plan.Matches(&after) {
		t.Fatal("the planned text does not match itself")
	}
	after.Path2 = "na"
	if plan.Matches(&after) {
		t.Fatal("a re-read showing the old path2 matched")
	}
	same, err := PlanAdTextChange(adTextSearch(), AdTextChange{Path1: sp(" kubecon ")})
	if err != nil || !same.Empty() {
		t.Fatalf("unchanged: plan %+v err %v", same, err)
	}
}

// UpdateAdText's outcomes: a definite 400 is a refusal; a 400 after a retried 429, a 5xx, and a 2xx
// that does not name the ad are UNCONFIRMED and never a refusal.
func TestUpdateAdText_Outcomes(t *testing.T) {
	plan, err := PlanAdTextChange(adTextSearch(), AdTextChange{Path1: sp("kc")})
	if err != nil {
		t.Fatal(err)
	}
	const ack = `{"results":[{"resourceName":"customers/1234567890/ads/66"}]}`
	cases := []struct {
		name        string
		replies     []int // status per attempt; the last one repeats
		body        string
		refused     bool
		unconfirmed bool
	}{
		{"applied", []int{http.StatusOK}, ack, false, false},
		{"definite 400", []int{http.StatusBadRequest}, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`, true, false},
		{"400 after a retried 429", []int{http.StatusTooManyRequests, http.StatusBadRequest}, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`, false, true},
		{"5xx", []int{http.StatusInternalServerError}, `{"error":{"code":500,"status":"INTERNAL"}}`, false, true},
		{"2xx naming another ad", []int{http.StatusOK}, `{"results":[{"resourceName":"customers/1234567890/ads/67"}]}`, false, true},
		{"2xx with no results", []int{http.StatusOK}, `{}`, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				attempts int
				body     string
			)
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
			}))
			defer tokenSrv.Close()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				mu.Lock()
				i := attempts
				attempts++
				body = string(b)
				mu.Unlock()
				code := tc.replies[min(i, len(tc.replies)-1)]
				if code == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "0")
				}
				w.WriteHeader(code)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(srv.URL), WithClock(fixedClock()),
				withRetryBaseDelay(time.Millisecond))
			err := c.UpdateAdText(context.Background(), "66", plan)
			if got := errors.Is(err, ErrAdTextRefused); got != tc.refused {
				t.Fatalf("err = %v, refused = %v, want %v", err, got, tc.refused)
			}
			if got := IsOutcomeUnconfirmed(err); got != tc.unconfirmed {
				t.Fatalf("err = %v, unconfirmed = %v, want %v", err, got, tc.unconfirmed)
			}
			mu.Lock()
			defer mu.Unlock()
			if !strings.Contains(body, `"updateMask":"responsive_search_ad.path1"`) || !strings.Contains(body, `"path1":"kc"`) {
				t.Fatalf("body = %s", body)
			}
		})
	}
}
