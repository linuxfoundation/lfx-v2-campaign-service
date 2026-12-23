// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// recommendationsServer answers the campaign read with campRows and the recommendation search
// with rows, and records every query and request it sees.
func recommendationsServer(t *testing.T, campRows, rows []json.RawMessage) (*httptest.Server, func() []string, func() []string) {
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
		out := []json.RawMessage{}
		switch {
		case strings.Contains(req.Query, "FROM recommendation ") && rows != nil:
			out = rows
		case strings.Contains(req.Query, "FROM campaign ") && campRows != nil:
			out = campRows
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(searchResponse{Results: out})
	}))
	t.Cleanup(srv.Close)
	return srv,
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), queries...) },
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), seen...) }
}

// recCampaign is the campaign row; extra is spliced into campaign{} (the score fields).
func recCampaign(extra string) []json.RawMessage {
	return []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555","advertisingChannelType":"SEARCH"` + extra + `},"customer":{"currencyCode":"USD"}}`)}
}

// recRow builds one recommendation row; impact is the raw impact object, "" for none.
func recRow(campaignResource, id, typ, impact string) json.RawMessage {
	imp := ""
	if impact != "" {
		imp = `,"impact":` + impact
	}
	return json.RawMessage(fmt.Sprintf(`{"recommendation":{"resourceName":"customers/1234567890/recommendations/%s","type":%q,"campaign":%q%s}}`,
		id, typ, campaignResource, imp))
}

const recThisCampaign = "customers/1234567890/campaigns/555"

func TestGetRecommendations_ReadsScoreAndRecommendations(t *testing.T) {
	srv, queries, seen := recommendationsServer(t, recCampaign(`,"optimizationScore":0.82,"optimizationScoreWeight":12.5`), []json.RawMessage{
		recRow(recThisCampaign, "r2", "KEYWORD", `{"baseMetrics":{"impressions":1200,"clicks":48,"costMicros":"52000000"},"potentialMetrics":{"impressions":1500,"conversions":3.1}}`),
		recRow(recThisCampaign, "r1", "", ""),
		json.RawMessage(`{"recommendation":{"resourceName":"customers/1234567890/recommendations/r0","type":"CAMPAIGN_BUDGET","campaign":"` + recThisCampaign + `","dismissed":true,"impact":{}}}`),
	})
	got, err := newAccountsTestClient(t, srv).GetRecommendations(context.Background(), "555")
	if err != nil {
		t.Fatalf("GetRecommendations: %v", err)
	}
	if got.CampaignType != "SEARCH" || got.OptimizationScore == nil || *got.OptimizationScore != 0.82 ||
		got.OptimizationScoreWeight == nil || *got.OptimizationScoreWeight != 12.5 || got.Currency != "USD" || len(got.Rows) != 3 || got.Truncated {
		t.Fatalf("got %+v", got)
	}
	// By type then resource name; an absent type is UNSPECIFIED.
	if got.Rows[0].Type != "CAMPAIGN_BUDGET" || !got.Rows[0].Dismissed || got.Rows[0].Impact != nil ||
		got.Rows[1].Type != "KEYWORD" || got.Rows[2].Type != "UNSPECIFIED" || got.Rows[2].Impact != nil {
		t.Fatalf("rows = %+v", got.Rows)
	}
	imp := got.Rows[1].Impact
	if imp == nil || imp.Base == nil || imp.Potential == nil {
		t.Fatalf("impact = %+v", imp)
	}
	if *imp.Base.Impressions != 1200 || *imp.Base.Clicks != 48 || *imp.Base.CostMicros != 52000000 || imp.Base.Conversions != nil || imp.Base.ConversionsValue != nil {
		t.Errorf("base = %+v, want the absent metrics nil", imp.Base)
	}
	if *imp.Potential.Impressions != 1500 || *imp.Potential.Conversions != 3.1 || imp.Potential.Clicks != nil || imp.Potential.CostMicros != nil {
		t.Errorf("potential = %+v", imp.Potential)
	}
	q := queries()
	wantCamp := "SELECT campaign.id, campaign.advertising_channel_type, campaign.optimization_score, campaign.optimization_score_weight, " +
		"customer.currency_code FROM campaign WHERE campaign.id IN (555) AND campaign.status IN ('ENABLED', 'PAUSED')"
	wantRec := "SELECT recommendation.resource_name, recommendation.type, recommendation.campaign, recommendation.dismissed, " +
		"recommendation.impact FROM recommendation WHERE recommendation.campaign = 'customers/1234567890/campaigns/555' LIMIT 101"
	if len(q) != 2 || q[0] != wantCamp || q[1] != wantRec {
		t.Errorf("queries = %q", q)
	}
	for _, s := range seen() {
		if strings.Contains(s, ":mutate") || strings.Contains(s, "Recommendation") {
			t.Errorf("a read issued a write: %s", s)
		}
	}
}

// Google does not compute a score for every campaign: it stays absent, never zero.
func TestGetRecommendations_AbsentScoreStaysAbsent(t *testing.T) {
	srv, _, _ := recommendationsServer(t, recCampaign(""), nil)
	got, err := newAccountsTestClient(t, srv).GetRecommendations(context.Background(), "555")
	if err != nil || got.OptimizationScore != nil || got.OptimizationScoreWeight != nil || got.Rows == nil || len(got.Rows) != 0 {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestGetRecommendations_TruncatesAtTheCap(t *testing.T) {
	rows := make([]json.RawMessage, 0, maxRecommendationRows+1)
	for i := range maxRecommendationRows + 1 {
		rows = append(rows, recRow(recThisCampaign, fmt.Sprintf("r%03d", i), "KEYWORD", ""))
	}
	srv, _, _ := recommendationsServer(t, recCampaign(""), rows)
	got, err := newAccountsTestClient(t, srv).GetRecommendations(context.Background(), "555")
	if err != nil || !got.Truncated || len(got.Rows) != maxRecommendationRows {
		t.Fatalf("got %d rows truncated=%v, %v", len(got.Rows), got.Truncated, err)
	}
}

func TestGetRecommendations_AbsentCampaignIsNil(t *testing.T) {
	srv, queries, _ := recommendationsServer(t, []json.RawMessage{}, nil)
	got, err := newAccountsTestClient(t, srv).GetRecommendations(context.Background(), "555")
	if err != nil || got != nil {
		t.Fatalf("got %+v, %v; want nil, nil", got, err)
	}
	if n := len(queries()); n != 1 {
		t.Errorf("queries = %d, want only the campaign read", n)
	}
}

func TestGetRecommendations_RefusesUntrustedRows(t *testing.T) {
	for _, tc := range []struct {
		name string
		camp []json.RawMessage
		rows []json.RawMessage
		want string
	}{
		{"no channel type", []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"}}`)}, nil, "no advertising channel type"},
		{"another campaign row", []json.RawMessage{json.RawMessage(`{"campaign":{"id":"999","advertisingChannelType":"SEARCH"}}`)}, nil, "outside the requested campaign scope"},
		{"score above 1", recCampaign(`,"optimizationScore":1.5`), nil, "outside 0..1"},
		{"negative score", recCampaign(`,"optimizationScore":-0.1`), nil, "outside 0..1"},
		{"negative weight", recCampaign(`,"optimizationScoreWeight":-1`), nil, "weight"},
		{"another campaign", nil, []json.RawMessage{recRow("customers/1234567890/campaigns/999", "r1", "KEYWORD", "")}, "outside the requested campaign scope"},
		{"another customer's campaign", nil, []json.RawMessage{recRow("customers/9999999999/campaigns/555", "r1", "KEYWORD", "")}, "cannot be proven"},
		{"another customer's recommendation", nil, []json.RawMessage{json.RawMessage(`{"recommendation":{"resourceName":"customers/9999999999/recommendations/r1","campaign":"` + recThisCampaign + `"}}`)}, "not a recommendation resource name"},
		{"no resource name", nil, []json.RawMessage{json.RawMessage(`{"recommendation":{"campaign":"` + recThisCampaign + `"}}`)}, "not a recommendation resource name"},
		{"repeated", nil, []json.RawMessage{recRow(recThisCampaign, "r1", "KEYWORD", ""), recRow(recThisCampaign, "r1", "KEYWORD", "")}, "repeats a recommendation"},
		{"negative impressions", nil, []json.RawMessage{recRow(recThisCampaign, "r1", "KEYWORD", `{"baseMetrics":{"impressions":-1}}`)}, "not a usable figure"},
		{"bad cost", nil, []json.RawMessage{recRow(recThisCampaign, "r1", "KEYWORD", `{"potentialMetrics":{"costMicros":"x"}}`)}, "not a usable figure"},
		{"overlong type", nil, []json.RawMessage{recRow(recThisCampaign, "r1", strings.Repeat("X", 129), "")}, "type longer than"},
		{"duplicate key", nil, []json.RawMessage{json.RawMessage(`{"recommendation":{},"recommendation":{}}`)}, "same JSON key twice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			camp := tc.camp
			if camp == nil {
				camp = recCampaign("")
			}
			srv, _, _ := recommendationsServer(t, camp, tc.rows)
			_, err := newAccountsTestClient(t, srv).GetRecommendations(context.Background(), "555")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestGetRecommendations_RefusesBeforeContactingGoogle(t *testing.T) {
	for _, id := range []string{"", "007", "12a", "0", "1' OR '1'='1"} {
		srv, queries, _ := recommendationsServer(t, recCampaign(""), nil)
		if _, err := newAccountsTestClient(t, srv).GetRecommendations(context.Background(), id); err == nil {
			t.Errorf("id %q accepted", id)
		}
		if n := len(queries()); n != 0 {
			t.Errorf("id %q: %d queries sent, want 0", id, n)
		}
	}
}

func TestValidateRecommendationResourceName(t *testing.T) {
	c := NewClient(Credentials{}, AccountConfig{CustomerID: "1234567890"})
	for _, ok := range []string{"customers/1234567890/recommendations/r1", "customers/1234567890/recommendations/MTIz~NDU2-_="} {
		if err := c.ValidateRecommendationResourceName(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "customers/1234567890/recommendations/", "customers/9999999999/recommendations/r1",
		"customers/1234567890/recommendations/a/b", "customers/1234567890/recommendations/a b", "customers/1234567890/recommendations/a'",
		"customers/1234567890/campaigns/555", "customers/1234567890/recommendations/" + strings.Repeat("x", 600)} {
		if err := c.ValidateRecommendationResourceName(bad); !errors.Is(err, ErrRecommendationResourceName) {
			t.Errorf("%q: err = %v, want ErrRecommendationResourceName", bad, err)
		}
	}
}
