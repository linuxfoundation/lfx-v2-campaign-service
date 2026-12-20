// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// searchTermsWindow is a fixed 30-day window, so the queries are deterministic.
var searchTermsWindow = model.NewMonitorWindow(time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC), 30)

// searchTermsServer answers the campaign check with campRows and the search term query with
// termRows, routing on the FROM clause, and records every query and request it sees.
func searchTermsServer(t *testing.T, campRows, termRows []json.RawMessage) (*httptest.Server, func() []string, func() []string) {
	t.Helper()
	var (
		mu      sync.Mutex
		queries []string
		seen    []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if writeAccountsToken(w, r) {
			return
		}
		var req searchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decoding search request: %v", err)
		}
		mu.Lock()
		queries = append(queries, req.Query)
		mu.Unlock()
		rows := []json.RawMessage{}
		switch {
		case strings.Contains(req.Query, "FROM campaign ") && campRows != nil:
			rows = campRows
		case strings.Contains(req.Query, "FROM search_term_view") && termRows != nil:
			rows = termRows
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(searchResponse{Results: rows})
	}))
	t.Cleanup(srv.Close)
	return srv,
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), queries...) },
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), seen...) }
}

var liveCampaign555 = []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"}}`)}

// termRow builds one search term row; status "" omits the field.
func termRow(campaignID, adGroupID, term, status string, impressions int) json.RawMessage {
	s := ""
	if status != "" {
		s = `,"status":"` + status + `"`
	}
	return json.RawMessage(fmt.Sprintf(`{"campaign":{"id":%q},"adGroup":{"id":%q},"customer":{"currencyCode":"USD"},`+
		`"searchTermView":{"searchTerm":%q%s},"metrics":{"impressions":"%d","clicks":"3","costMicros":"4500000","conversions":1.5}}`,
		campaignID, adGroupID, term, s, impressions))
}

func TestGetSearchTerms_ReadsTermsStatusesAndMetrics(t *testing.T) {
	srv, queries, seen := searchTermsServer(t, liveCampaign555, []json.RawMessage{
		termRow("555", "11", "kubecon tickets", "EXCLUDED", 90),
		termRow("555", "11", "kubernetes conference", "NONE", 80),
		termRow("555", "12", "kubecon", "ADDED_EXCLUDED", 70),
		termRow("555", "12", "cloud native summit", "", 60),
		termRow("555", "12", "kcd", "SOMETHING_NEW", 50),
	})
	got, err := newAccountsTestClient(t, srv).GetSearchTerms(context.Background(), "555", searchTermsWindow)
	if err != nil {
		t.Fatalf("GetSearchTerms: %v", err)
	}
	if len(got.Rows) != 5 || got.Truncated || got.Currency != "USD" {
		t.Fatalf("rows = %d truncated = %v currency = %q, want 5 false USD", len(got.Rows), got.Truncated, got.Currency)
	}
	r := got.Rows[0]
	if r.SearchTerm != "kubecon tickets" || r.AdGroupID != "11" || r.Status != "EXCLUDED" ||
		r.Impressions != 90 || r.Clicks != 3 || r.CostMicros != 4500000 || r.Conversions != 1.5 {
		t.Errorf("first row = %+v", r)
	}
	for i, want := range []string{"EXCLUDED", "NONE", "ADDED_EXCLUDED", "UNKNOWN", "UNKNOWN"} {
		if got.Rows[i].Status != want {
			t.Errorf("row %d status = %q, want %q", i, got.Rows[i].Status, want)
		}
	}

	q := queries()
	if len(q) != 2 {
		t.Fatalf("queries = %d, want 2", len(q))
	}
	if !strings.Contains(q[0], "FROM campaign WHERE campaign.id IN (555) AND campaign.status IN ('ENABLED', 'PAUSED')") {
		t.Errorf("campaign check = %s", q[0])
	}
	for _, want := range []string{
		"FROM search_term_view", "search_term_view.search_term", "search_term_view.status",
		"segments.date BETWEEN '2026-11-20' AND '2026-12-19'", "campaign.id IN (555)",
		"ORDER BY metrics.impressions DESC", fmt.Sprintf("LIMIT %d", maxSearchTermRows+1),
	} {
		if !strings.Contains(q[1], want) {
			t.Errorf("search term query missing %q: %s", want, q[1])
		}
	}
	for _, s := range seen() {
		if strings.Contains(s, ":mutate") {
			t.Errorf("a read issued a mutate: %s", s)
		}
	}
}

func TestSearchTermAddedExcluded(t *testing.T) {
	for status, want := range map[string][2]bool{
		"ADDED": {true, false}, "EXCLUDED": {false, true}, "ADDED_EXCLUDED": {true, true},
		"NONE": {false, false}, "UNKNOWN": {false, false},
	} {
		if a, e := SearchTermAdded(status), SearchTermExcluded(status); a != want[0] || e != want[1] {
			t.Errorf("%s: added %v excluded %v, want %v", status, a, e, want)
		}
	}
}

func TestGetSearchTerms_AbsentCampaignIsNil(t *testing.T) {
	srv, queries, _ := searchTermsServer(t, []json.RawMessage{}, nil)
	got, err := newAccountsTestClient(t, srv).GetSearchTerms(context.Background(), "555", searchTermsWindow)
	if err != nil || got != nil {
		t.Fatalf("got %+v, %v; want nil, nil for a campaign Google no longer holds live", got, err)
	}
	if n := len(queries()); n != 1 {
		t.Errorf("queries = %d, want only the campaign check", n)
	}
}

func TestGetSearchTerms_RefusesUntrustedRows(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows []json.RawMessage
		want string
	}{
		{"another campaign", []json.RawMessage{termRow("555", "11", "a", "NONE", 5), termRow("999", "11", "b", "NONE", 4)}, "outside the requested campaign scope"},
		{"same term twice in one ad group", []json.RawMessage{termRow("555", "11", "a", "NONE", 5), termRow("555", "11", "a", "NONE", 4)}, "repeats a search term"},
		{"no ad group", []json.RawMessage{termRow("555", "", "a", "NONE", 5)}, "no canonical ad group id"},
		{"non-canonical ad group", []json.RawMessage{termRow("555", "007", "a", "NONE", 5)}, "no canonical ad group id"},
		{"non-numeric ad group", []json.RawMessage{termRow("555", "abc", "a", "NONE", 5)}, "no canonical ad group id"},
		{"blank term", []json.RawMessage{termRow("555", "11", " ", "NONE", 5)}, "missing its search term"},
		{"negative conversions", []json.RawMessage{json.RawMessage(strings.Replace(string(termRow("555", "11", "a", "NONE", 5)), `"conversions":1.5`, `"conversions":-1`, 1))}, "conversions is not a usable count"},
		{"negative metric", []json.RawMessage{termRow("555", "11", "a", "NONE", -1)}, "negative metric"},
		{"duplicate key", []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"},"campaign":{"id":"555"}}`)}, "same JSON key twice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := searchTermsServer(t, liveCampaign555, tc.rows)
			_, err := newAccountsTestClient(t, srv).GetSearchTerms(context.Background(), "555", searchTermsWindow)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestGetSearchTerms_SameTermInTwoAdGroupsIsTwoRows(t *testing.T) {
	srv, _, _ := searchTermsServer(t, liveCampaign555, []json.RawMessage{termRow("555", "11", "a", "NONE", 5), termRow("555", "12", "a", "NONE", 4)})
	got, err := newAccountsTestClient(t, srv).GetSearchTerms(context.Background(), "555", searchTermsWindow)
	if err != nil || len(got.Rows) != 2 {
		t.Fatalf("got %+v, %v; want two rows", got, err)
	}
}

func TestGetSearchTerms_TruncatesButChecksTheProbeRow(t *testing.T) {
	rows := make([]json.RawMessage, 0, maxSearchTermRows+1)
	for i := range maxSearchTermRows + 1 {
		rows = append(rows, termRow("555", "11", fmt.Sprintf("term %d", i), "NONE", 1000-i))
	}
	srv, _, _ := searchTermsServer(t, liveCampaign555, rows)
	got, err := newAccountsTestClient(t, srv).GetSearchTerms(context.Background(), "555", searchTermsWindow)
	if err != nil {
		t.Fatalf("GetSearchTerms: %v", err)
	}
	if len(got.Rows) != maxSearchTermRows || !got.Truncated {
		t.Errorf("rows = %d truncated = %v, want %d true", len(got.Rows), got.Truncated, maxSearchTermRows)
	}

	rows[maxSearchTermRows] = termRow("999", "11", "foreign", "NONE", 1)
	srv2, _, _ := searchTermsServer(t, liveCampaign555, rows)
	if _, err := newAccountsTestClient(t, srv2).GetSearchTerms(context.Background(), "555", searchTermsWindow); err == nil {
		t.Fatal("a foreign probe row was accepted; the probe must be scope-checked too")
	}
}

func TestGetSearchTerms_MixedCurrencyIsAbsent(t *testing.T) {
	eur := json.RawMessage(strings.Replace(string(termRow("555", "12", "b", "NONE", 4)), "USD", "EUR", 1))
	srv, _, _ := searchTermsServer(t, liveCampaign555, []json.RawMessage{termRow("555", "11", "a", "NONE", 5), eur})
	got, err := newAccountsTestClient(t, srv).GetSearchTerms(context.Background(), "555", searchTermsWindow)
	if err != nil || got.Currency != "" {
		t.Fatalf("currency = %q, err = %v; want absent when rows disagree", got.Currency, err)
	}
}

func TestGetSearchTerms_RefusesBeforeContactingGoogle(t *testing.T) {
	for _, id := range []string{"", "007", "12a", "0"} {
		srv, queries, _ := searchTermsServer(t, liveCampaign555, nil)
		if _, err := newAccountsTestClient(t, srv).GetSearchTerms(context.Background(), id, searchTermsWindow); err == nil {
			t.Errorf("id %q accepted", id)
		}
		if n := len(queries()); n != 0 {
			t.Errorf("id %q: %d queries sent, want 0", id, n)
		}
	}
	srv, queries, _ := searchTermsServer(t, liveCampaign555, nil)
	if _, err := newAccountsTestClient(t, srv).GetSearchTerms(context.Background(), "555", model.MonitorWindow{}); err == nil {
		t.Error("an empty window was accepted")
	}
	if n := len(queries()); n != 0 {
		t.Errorf("empty window: %d queries sent, want 0", n)
	}
}
