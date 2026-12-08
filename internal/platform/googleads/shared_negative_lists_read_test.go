// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// sharedSetListServer answers every googleAds:search with body and records the requests.
func sharedSetListServer(t *testing.T, body string) (*httptest.Server, func() ([]string, []string)) {
	t.Helper()
	var (
		mu       sync.Mutex
		requests []string
		queries  []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if writeAccountsToken(w, r) {
			return
		}
		var req searchRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		queries = append(queries, req.Query)
		mu.Unlock()
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, func() ([]string, []string) {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), requests...), append([]string(nil), queries...)
	}
}

// The read is one googleAds:search on the client's customer, selecting ENABLED NEGATIVE_KEYWORDS
// sets with LIMIT = the caller's limit, and each row decodes into what a picker shows. An absent
// memberCount stays absent rather than becoming 0.
func TestListSharedNegativeKeywordLists_QueryAndParse(t *testing.T) {
	srv, recorded := sharedSetListServer(t, `{"results":[`+
		`{"sharedSet":{"resourceName":"customers/1234567890/sharedSets/111","id":"111","name":"Brand negatives","memberCount":"177","type":"NEGATIVE_KEYWORDS","status":"ENABLED"}},`+
		`{"sharedSet":{"resourceName":"customers/1234567890/sharedSets/222","id":"222","name":"Jobs","type":"NEGATIVE_KEYWORDS","status":"ENABLED"}}`+
		`]}`)

	got, err := newConversionTestClient(t, srv).ListSharedNegativeKeywordLists(context.Background(), 501)
	if err != nil {
		t.Fatalf("ListSharedNegativeKeywordLists: %v", err)
	}
	requests, queries := recorded()
	if len(requests) != 1 || requests[0] != "POST /v23/customers/1234567890/googleAds:search" {
		t.Fatalf("requests = %v, want exactly one googleAds:search on the client's customer", requests)
	}
	for _, f := range []string{
		"shared_set.id", "shared_set.resource_name", "shared_set.name", "shared_set.member_count",
		"shared_set.type", "shared_set.status", "FROM shared_set",
		"WHERE shared_set.type = 'NEGATIVE_KEYWORDS' AND shared_set.status = 'ENABLED'",
		"ORDER BY shared_set.name LIMIT 501",
	} {
		if !strings.Contains(queries[0], f) {
			t.Errorf("query %q is missing %s", queries[0], f)
		}
	}
	if len(got) != 2 {
		t.Fatalf("got %d lists, want 2: %+v", len(got), got)
	}
	if g := got[0]; g.ResourceName != "customers/1234567890/sharedSets/111" || g.ID != "111" || g.Name != "Brand negatives" ||
		g.Status != "ENABLED" || g.MemberCount == nil || *g.MemberCount != 177 {
		t.Errorf("list 0 = %+v", g)
	}
	if g := got[1]; g.ID != "222" || g.MemberCount != nil {
		t.Errorf("list 1 = %+v, want member_count absent when Google sent none", g)
	}
	// Every offered resource name must be one the Search create's validator accepts.
	names := []string{got[0].ResourceName, got[1].ResourceName}
	if _, verr := validateSharedNegativeKeywordLists(campaignKindSearch, "1234567890", names); verr != nil {
		t.Errorf("offered lists are refused by validateSharedNegativeKeywordLists: %v", verr)
	}
}

// An account with no enabled list is an empty, non-nil list, not an error.
func TestListSharedNegativeKeywordLists_EmptyIsAnEmptyList(t *testing.T) {
	srv, _ := sharedSetListServer(t, `{}`)
	got, err := newConversionTestClient(t, srv).ListSharedNegativeKeywordLists(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListSharedNegativeKeywordLists: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Errorf("got %#v, want a non-nil empty list", got)
	}
}

// The caller's limit is what bounds the read: as many rows as the LIMIT returns are returned, so
// a caller asking for cap+1 can report truncation.
func TestListSharedNegativeKeywordLists_ReturnsUpToTheLimit(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"results":[`)
	for i := 0; i <= MaxSharedNegativeKeywordListRows; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"sharedSet":{"resourceName":"customers/1234567890/sharedSets/%d","id":"%d","name":"n%d","type":"NEGATIVE_KEYWORDS","status":"ENABLED"}}`, i+1, i+1, i)
	}
	b.WriteString(`]}`)
	srv, recorded := sharedSetListServer(t, b.String())
	got, err := newConversionTestClient(t, srv).ListSharedNegativeKeywordLists(context.Background(), MaxSharedNegativeKeywordListRows+1)
	if err != nil {
		t.Fatalf("ListSharedNegativeKeywordLists: %v", err)
	}
	if len(got) != MaxSharedNegativeKeywordListRows+1 {
		t.Errorf("got %d lists, want %d", len(got), MaxSharedNegativeKeywordListRows+1)
	}
	if _, queries := recorded(); !strings.HasSuffix(queries[0], fmt.Sprintf("LIMIT %d", MaxSharedNegativeKeywordListRows+1)) {
		t.Errorf("query %q, want LIMIT %d", queries[0], MaxSharedNegativeKeywordListRows+1)
	}
}

// A row that cannot be offered fails the whole read rather than being skipped.
func TestListSharedNegativeKeywordLists_UntrustedRowFailsTheRead(t *testing.T) {
	cases := []struct {
		name string
		row  string
	}{
		{"missing id", `{"resourceName":"customers/1234567890/sharedSets/222","name":"x","type":"NEGATIVE_KEYWORDS","status":"ENABLED"}`},
		{"missing resource name", `{"id":"222","name":"x","type":"NEGATIVE_KEYWORDS","status":"ENABLED"}`},
		{"another account", `{"resourceName":"customers/9999999999/sharedSets/222","id":"222","name":"x","type":"NEGATIVE_KEYWORDS","status":"ENABLED"}`},
		{"id differs from resource name", `{"resourceName":"customers/1234567890/sharedSets/333","id":"222","name":"x","type":"NEGATIVE_KEYWORDS","status":"ENABLED"}`},
		{"non-canonical id", `{"resourceName":"customers/1234567890/sharedSets/0222","id":"0222","name":"x","type":"NEGATIVE_KEYWORDS","status":"ENABLED"}`},
		{"another type", `{"resourceName":"customers/1234567890/sharedSets/222","id":"222","name":"x","type":"NEGATIVE_PLACEMENTS","status":"ENABLED"}`},
		{"not enabled", `{"resourceName":"customers/1234567890/sharedSets/222","id":"222","name":"x","type":"NEGATIVE_KEYWORDS","status":"REMOVED"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := sharedSetListServer(t, `{"results":[`+
				`{"sharedSet":{"resourceName":"customers/1234567890/sharedSets/111","id":"111","name":"ok","type":"NEGATIVE_KEYWORDS","status":"ENABLED"}},`+
				`{"sharedSet":`+tc.row+`}]}`)
			if got, err := newConversionTestClient(t, srv).ListSharedNegativeKeywordLists(context.Background(), 10); err == nil {
				t.Fatalf("got %+v, want an error", got)
			}
		})
	}
}

// A non-positive limit is refused before any request.
func TestListSharedNegativeKeywordLists_RefusesANonPositiveLimit(t *testing.T) {
	srv, recorded := sharedSetListServer(t, `{}`)
	if _, err := newConversionTestClient(t, srv).ListSharedNegativeKeywordLists(context.Background(), 0); err == nil {
		t.Fatal("want an error for limit 0")
	}
	if requests, _ := recorded(); len(requests) != 0 {
		t.Errorf("requests = %v, want none", requests)
	}
}
