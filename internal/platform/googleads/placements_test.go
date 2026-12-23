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

// placementsServer answers the campaign check with campRows and either placement query with
// rows, routing on the view, and records every query and request it sees.
func placementsServer(t *testing.T, campRows, rows []json.RawMessage) (*httptest.Server, func() []string, func() []string) {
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
		case strings.Contains(req.Query, "placement_view") && rows != nil:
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

// detailRow builds one detail_placement_view row.
func detailRow(campaignID, adGroupID, placement string, impressions int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"campaign":{"id":%q},"adGroup":{"id":%q},"customer":{"currencyCode":"USD"},`+
		`"detailPlacementView":{"placement":%q,"displayName":"Site %s","placementType":"WEBSITE","targetUrl":"https://%s"},`+
		`"metrics":{"impressions":"%d","clicks":"7","costMicros":"2500000","conversions":0.5}}`,
		campaignID, adGroupID, placement, placement, placement, impressions))
}

// pmaxRow builds one performance_max_placement_view row: impressions is its only metric.
func pmaxRow(campaignID, placement, placementType string, impressions int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"campaign":{"id":%q},`+
		`"performanceMaxPlacementView":{"placement":%q,"placementType":%q},"metrics":{"impressions":"%d"}}`,
		campaignID, placement, placementType, impressions))
}

func TestGetPlacements_DisplayReadsDetailPlacementView(t *testing.T) {
	for _, channel := range []string{"DISPLAY", "DEMAND_GEN"} {
		srv, queries, seen := placementsServer(t, liveCampaignOfType(channel), []json.RawMessage{
			detailRow("555", "11", "a.example", 90),
			detailRow("555", "12", "a.example", 90),
			detailRow("555", "11", "b.example", 40),
		})
		got, err := newAccountsTestClient(t, srv).GetPlacements(context.Background(), "555", searchTermsWindow)
		if err != nil {
			t.Fatalf("%s: GetPlacements: %v", channel, err)
		}
		if got.CampaignType != channel || got.Source != PlacementSourceDetailView || got.MissingFields == nil || len(got.MissingFields) != 0 ||
			got.Currency != "USD" || len(got.Rows) != 3 || got.Truncated {
			t.Fatalf("%s: got %+v", channel, got)
		}
		r := got.Rows[0]
		if r.Placement != "a.example" || r.AdGroupID != "11" || r.PlacementType != "WEBSITE" || r.DisplayName != "Site a.example" ||
			r.TargetURL != "https://a.example" || r.Impressions != 90 || r.Clicks == nil || *r.Clicks != 7 ||
			r.CostMicros == nil || *r.CostMicros != 2500000 || r.Conversions == nil || *r.Conversions != 0.5 {
			t.Errorf("%s: first row = %+v", channel, r)
		}
		if got.Rows[1].AdGroupID != "12" {
			t.Errorf("%s: the same placement in another ad group is its own row: %+v", channel, got.Rows)
		}
		q := queries()
		want := "SELECT campaign.id, ad_group.id, customer.currency_code, detail_placement_view.placement, " +
			"detail_placement_view.display_name, detail_placement_view.placement_type, detail_placement_view.target_url, " +
			"metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions FROM detail_placement_view " +
			"WHERE segments.date BETWEEN '2026-11-20' AND '2026-12-19' AND campaign.id IN (555) ORDER BY metrics.impressions DESC LIMIT 201"
		if len(q) != 2 || q[1] != want {
			t.Errorf("%s: queries = %q\nwant %s", channel, q, want)
		}
		for _, s := range seen() {
			if strings.Contains(s, ":mutate") {
				t.Errorf("a read issued a mutate: %s", s)
			}
		}
	}
}

// performance_max_placement_view reports impressions only: the other metrics and the ad group
// are nil and named in MissingFields, never zero.
func TestGetPlacements_PMaxReadsImpressionsOnlyAndNamesTheRest(t *testing.T) {
	srv, queries, _ := placementsServer(t, liveCampaignOfType("PERFORMANCE_MAX"), []json.RawMessage{
		pmaxRow("555", "dQw4w9WgXcQ", "YOUTUBE_VIDEO", 30),
		pmaxRow("555", "com.example.app", "", 20),
	})
	got, err := newAccountsTestClient(t, srv).GetPlacements(context.Background(), "555", searchTermsWindow)
	if err != nil {
		t.Fatalf("GetPlacements: %v", err)
	}
	if got.Source != PlacementSourcePMaxView || strings.Join(got.MissingFields, ",") != "ad_group_id,clicks,cost_micros,conversions" ||
		got.Currency != "" || len(got.Rows) != 2 {
		t.Fatalf("got %+v", got)
	}
	for _, r := range got.Rows {
		if r.AdGroupID != "" || r.Clicks != nil || r.CostMicros != nil || r.Conversions != nil {
			t.Errorf("PMax row reports a field the view does not have: %+v", r)
		}
	}
	if got.Rows[0].Impressions != 30 || got.Rows[1].PlacementType != "UNSPECIFIED" {
		t.Errorf("rows = %+v", got.Rows)
	}
	want := "SELECT campaign.id, performance_max_placement_view.placement, performance_max_placement_view.display_name, " +
		"performance_max_placement_view.placement_type, performance_max_placement_view.target_url, metrics.impressions " +
		"FROM performance_max_placement_view WHERE segments.date BETWEEN '2026-11-20' AND '2026-12-19' AND campaign.id IN (555) " +
		"ORDER BY metrics.impressions DESC LIMIT 201"
	if q := queries(); len(q) != 2 || q[1] != want {
		t.Errorf("queries = %q\nwant %s", q, want)
	}
}

func TestGetPlacements_TruncatesAtTheCap(t *testing.T) {
	rows := make([]json.RawMessage, 0, maxPlacementRows+1)
	for i := range maxPlacementRows + 1 {
		rows = append(rows, detailRow("555", "11", fmt.Sprintf("p%03d.example", i), 1000-i))
	}
	srv, _, _ := placementsServer(t, liveCampaignOfType("DISPLAY"), rows)
	got, err := newAccountsTestClient(t, srv).GetPlacements(context.Background(), "555", searchTermsWindow)
	if err != nil || !got.Truncated || len(got.Rows) != maxPlacementRows {
		t.Fatalf("got %d rows truncated=%v, %v", len(got.Rows), got.Truncated, err)
	}
}

func TestGetPlacements_RefusesOtherCampaignTypesBeforeTheRead(t *testing.T) {
	for _, channel := range []string{"SEARCH", "VIDEO", "SHOPPING"} {
		srv, queries, _ := placementsServer(t, liveCampaignOfType(channel), nil)
		_, err := newAccountsTestClient(t, srv).GetPlacements(context.Background(), "555", searchTermsWindow)
		if !errors.Is(err, ErrPlacementsCampaignType) {
			t.Errorf("%s: err = %v, want ErrPlacementsCampaignType", channel, err)
		}
		if n := len(queries()); n != 1 {
			t.Errorf("%s: queries = %d, want only the campaign check", channel, n)
		}
	}
}

func TestGetPlacements_AbsentCampaignIsNil(t *testing.T) {
	srv, queries, _ := placementsServer(t, []json.RawMessage{}, nil)
	got, err := newAccountsTestClient(t, srv).GetPlacements(context.Background(), "555", searchTermsWindow)
	if err != nil || got != nil {
		t.Fatalf("got %+v, %v; want nil, nil", got, err)
	}
	if n := len(queries()); n != 1 {
		t.Errorf("queries = %d, want only the campaign check", n)
	}
}

func TestGetPlacements_RefusesUntrustedRows(t *testing.T) {
	pmax := liveCampaignOfType("PERFORMANCE_MAX")
	for _, tc := range []struct {
		name string
		camp []json.RawMessage
		rows []json.RawMessage
		want string
	}{
		{"no channel type", []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"}}`)}, nil, "no advertising channel type"},
		{"another campaign", nil, []json.RawMessage{detailRow("555", "11", "a", 5), detailRow("999", "11", "b", 4)}, "outside the requested campaign scope"},
		{"same placement twice in one ad group", nil, []json.RawMessage{detailRow("555", "11", "a", 5), detailRow("555", "11", "a", 4)}, "repeats a placement in the same ad group"},
		{"same PMax placement twice", pmax, []json.RawMessage{pmaxRow("555", "a", "WEBSITE", 5), pmaxRow("555", "a", "WEBSITE", 4)}, "repeats a placement"},
		{"no placement", nil, []json.RawMessage{detailRow("555", "11", " ", 5)}, "missing its placement"},
		{"no ad group", nil, []json.RawMessage{detailRow("555", "", "a", 5)}, "no canonical ad group id"},
		{"negative metric", nil, []json.RawMessage{detailRow("555", "11", "a", -1)}, "negative metric"},
		{"negative PMax impressions", pmax, []json.RawMessage{pmaxRow("555", "a", "WEBSITE", -1)}, "negative metric"},
		{"unparseable PMax impressions", pmax, []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"},"performanceMaxPlacementView":{"placement":"a"},"metrics":{"impressions":"x"}}`)}, "unparseable"},
		{"duplicate key", nil, []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"},"campaign":{"id":"555"}}`)}, "same JSON key twice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			camp := tc.camp
			if camp == nil {
				camp = liveCampaignOfType("DISPLAY")
			}
			srv, _, _ := placementsServer(t, camp, tc.rows)
			_, err := newAccountsTestClient(t, srv).GetPlacements(context.Background(), "555", searchTermsWindow)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestGetPlacements_MixedCurrencyIsAbsent(t *testing.T) {
	eur := json.RawMessage(strings.Replace(string(detailRow("555", "11", "b", 4)), "USD", "EUR", 1))
	srv, _, _ := placementsServer(t, liveCampaignOfType("DISPLAY"), []json.RawMessage{detailRow("555", "11", "a", 5), eur})
	got, err := newAccountsTestClient(t, srv).GetPlacements(context.Background(), "555", searchTermsWindow)
	if err != nil || got.Currency != "" {
		t.Fatalf("currency = %+v, err = %v; want absent when rows disagree", got, err)
	}
}

func TestGetPlacements_RefusesBeforeContactingGoogle(t *testing.T) {
	for _, id := range []string{"", "007", "12a", "0"} {
		srv, queries, _ := placementsServer(t, liveCampaignOfType("DISPLAY"), nil)
		if _, err := newAccountsTestClient(t, srv).GetPlacements(context.Background(), id, searchTermsWindow); err == nil {
			t.Errorf("id %q accepted", id)
		}
		if n := len(queries()); n != 0 {
			t.Errorf("id %q: %d queries sent, want 0", id, n)
		}
	}
}
