// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestResolveTargetingEntityNames_RequestShape(t *testing.T) {
	var gotQuery atomic.Value
	srv, calls := typeaheadServer(t, http.StatusOK, `{"elements":[]}`, &gotQuery)
	c := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv.URL))

	got, err := c.ResolveTargetingEntityNames(context.Background(), []string{
		"urn:li:industry:4", "urn:li:function:8", "urn:li:geo:103644278", "urn:li:industry:4", "SIZE_11_TO_50", "urn:li:geo:0",
	})
	if err != nil {
		t.Fatalf("ResolveTargetingEntityNames: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Errorf("an empty answer = %v, want a non-nil empty map", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("requests = %d, want 1", calls.Load())
	}
	// Only industry and geo URNs with a canonical id, de-duplicated, each percent-encoded
	// inside one Rest.li List().
	want := "q=urns&queryVersion=QUERY_USES_URNS&urns=List(urn%3Ali%3Aindustry%3A4,urn%3Ali%3Ageo%3A103644278)"
	if q, _ := gotQuery.Load().(string); q != want {
		t.Errorf("query string\n got %s\nwant %s", q, want)
	}
}

func TestResolveTargetingEntityNames_NothingNameableSendsNothing(t *testing.T) {
	srv, calls := typeaheadServer(t, http.StatusOK, `{"elements":[]}`, nil)
	c := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv.URL))
	got, err := c.ResolveTargetingEntityNames(context.Background(), []string{"urn:li:seniority:5", "SIZE_1", ""})
	if err != nil || len(got) != 0 || calls.Load() != 0 {
		t.Errorf("got %v, %v after %d requests, want an empty map and no request", got, err, calls.Load())
	}
}

func TestResolveTargetingEntityNames_KeepsOnlyAskedURNsWithUsableNames(t *testing.T) {
	body := `{"elements":[
		{"urn":"urn:li:industry:4","facetUrn":"urn:li:adTargetingFacet:industries","name":" Software Development "},
		{"urn":"urn:li:industry:4","name":"second answer ignored"},
		{"urn":"urn:li:geo:103644278","name":"   "},
		{"urn":"urn:li:geo:101165590","name":"United\u0007Kingdom"},
		{"urn":"urn:li:geo:105015875","name":"` + strings.Repeat("x", maxTargetingNameRunes+1) + `"},
		{"urn":"urn:li:geo:104738515","name":"Ireland"},
		{"urn":"urn:li:geo:999","name":"never asked for"},
		{"name":"no urn"}
	]}`
	srv, _ := typeaheadServer(t, http.StatusOK, body, nil)
	c := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv.URL))

	got, err := c.ResolveTargetingEntityNames(context.Background(), []string{
		"urn:li:industry:4", "urn:li:geo:103644278", "urn:li:geo:101165590", "urn:li:geo:105015875", "urn:li:geo:104738515",
	})
	if err != nil {
		t.Fatalf("ResolveTargetingEntityNames: %v", err)
	}
	want := map[string]string{"urn:li:industry:4": "Software Development", "urn:li:geo:104738515": "Ireland"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestResolveTargetingEntityNames_BatchesPerRequestLimit(t *testing.T) {
	var mu sync.Mutex
	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		list := strings.TrimSuffix(strings.TrimPrefix(r.URL.Query().Get("urns"), "List("), ")")
		urns := strings.Split(list, ",")
		mu.Lock()
		sizes = append(sizes, len(urns))
		mu.Unlock()
		var els []string
		for _, u := range urns {
			els = append(els, fmt.Sprintf(`{"urn":%q,"name":"n-%s"}`, u, u))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"elements":[`+strings.Join(els, ",")+`]}`)
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv.URL))

	urns := make([]string, MaxTargetingNameURNsPerRequest+1)
	for i := range urns {
		urns[i] = fmt.Sprintf("urn:li:geo:%d", i+1)
	}
	got, err := c.ResolveTargetingEntityNames(context.Background(), urns)
	if err != nil {
		t.Fatalf("ResolveTargetingEntityNames: %v", err)
	}
	mu.Lock()
	gotSizes := append([]int(nil), sizes...)
	mu.Unlock()
	if len(gotSizes) != 2 || gotSizes[0] != MaxTargetingNameURNsPerRequest || gotSizes[1] != 1 {
		t.Errorf("batch sizes = %v, want [%d 1]", gotSizes, MaxTargetingNameURNsPerRequest)
	}
	if len(got) != len(urns) || got["urn:li:geo:51"] != "n-urn:li:geo:51" {
		t.Errorf("got %d names (geo:51 = %q), want %d", len(got), got["urn:li:geo:51"], len(urns))
	}
}

// A failure is returned, with no names, after ONE request: a 429 is not retried.
func TestResolveTargetingEntityNames_UpstreamFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"429":         {http.StatusTooManyRequests, `{"message":"throttled"}`},
		"500":         {http.StatusInternalServerError, `{}`},
		"no elements": {http.StatusOK, `{}`},
	} {
		t.Run(name, func(t *testing.T) {
			srv, calls := typeaheadServer(t, tc.status, tc.body, nil)
			c := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv.URL))
			got, err := c.ResolveTargetingEntityNames(context.Background(), []string{"urn:li:industry:4"})
			if err == nil || got != nil {
				t.Errorf("got %v, %v; want an error and no names", got, err)
			}
			if calls.Load() != 1 {
				t.Errorf("requests = %d, want 1 (sent once)", calls.Load())
			}
		})
	}
}

// encoding/json turns invalid UTF-8 and a lone surrogate into U+FFFD without an error; such a
// name was damaged on the wire and is dropped.
func TestResolveTargetingEntityNames_DropsDamagedNames(t *testing.T) {
	body := "{\"elements\":[" +
		`{"urn":"urn:li:industry:4","name":"Soft\uD800ware"},` +
		"{\"urn\":\"urn:li:geo:104738515\",\"name\":\"Ire\xffland\"}," +
		`{"urn":"urn:li:geo:103644278","name":"United States"}` +
		"]}"
	srv, _ := typeaheadServer(t, http.StatusOK, body, nil)
	c := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv.URL))
	got, err := c.ResolveTargetingEntityNames(context.Background(), []string{"urn:li:industry:4", "urn:li:geo:104738515", "urn:li:geo:103644278"})
	if err != nil {
		t.Fatalf("ResolveTargetingEntityNames: %v", err)
	}
	if len(got) != 1 || got["urn:li:geo:103644278"] != "United States" {
		t.Errorf("got %q, want only United States", got)
	}
}
