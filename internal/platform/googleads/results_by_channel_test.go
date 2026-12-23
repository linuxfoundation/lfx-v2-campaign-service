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

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// resultsByChannelServer answers the campaign check with campRows and the by-channel query with
// rows, routing on the segment, and records every query and request it sees.
func resultsByChannelServer(t *testing.T, campRows, rows []json.RawMessage) (*httptest.Server, func() []string, func() []string) {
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
		case strings.Contains(req.Query, "segments.ad_network_type") && rows != nil:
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

func liveCampaignOfType(channel string) []json.RawMessage {
	return []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555","advertisingChannelType":"` + channel + `"}}`)}
}

// networkRow builds one by-channel row; network "" omits the segment, as Google does for
// UNSPECIFIED.
func networkRow(campaignID, network string, impressions int) json.RawMessage {
	seg := `{}`
	if network != "" {
		seg = `{"adNetworkType":"` + network + `"}`
	}
	return json.RawMessage(fmt.Sprintf(`{"campaign":{"id":%q},"customer":{"currencyCode":"USD"},"segments":%s,`+
		`"metrics":{"impressions":"%d","clicks":"7","costMicros":"2500000","conversions":0.5}}`, campaignID, seg, impressions))
}

func TestGetResultsByChannel_ReadsEveryNetworkWithLabels(t *testing.T) {
	srv, queries, seen := resultsByChannelServer(t, liveCampaignOfType("PERFORMANCE_MAX"), []json.RawMessage{
		networkRow("555", "YOUTUBE", 90),
		networkRow("555", "CONTENT", 80),
		networkRow("555", "SEARCH", 70),
		networkRow("555", "MIXED", 60),
		networkRow("555", "SOMETHING_NEW", 50),
		networkRow("555", "", 40),
	})
	got, err := newAccountsTestClient(t, srv).GetResultsByChannel(context.Background(), "555", searchTermsWindow)
	if err != nil {
		t.Fatalf("GetResultsByChannel: %v", err)
	}
	if got.CampaignType != "PERFORMANCE_MAX" || got.Currency != "USD" || len(got.Rows) != 6 {
		t.Fatalf("got %+v", got)
	}
	for i, want := range [][2]string{
		{"YOUTUBE", "YouTube"}, {"CONTENT", "Display"}, {"SEARCH", "Google Search"}, {"MIXED", "Cross-network"},
		// An unknown network passes through, label included, rather than being dropped.
		{"SOMETHING_NEW", "SOMETHING_NEW"}, {"UNSPECIFIED", "Not specified"},
	} {
		if r := got.Rows[i]; r.Network != want[0] || r.Label != want[1] {
			t.Errorf("row %d = %s/%s, want %s/%s", i, r.Network, r.Label, want[0], want[1])
		}
	}
	if r := got.Rows[0]; r.Impressions != 90 || r.Clicks != 7 || r.CostMicros != 2500000 || r.Conversions != 0.5 {
		t.Errorf("first row metrics = %+v", r)
	}
	q := queries()
	if len(q) != 2 {
		t.Fatalf("queries = %d, want 2", len(q))
	}
	if !strings.Contains(q[0], "SELECT campaign.id, campaign.advertising_channel_type FROM campaign WHERE campaign.id IN (555) AND campaign.status IN ('ENABLED', 'PAUSED')") {
		t.Errorf("campaign check = %s", q[0])
	}
	want := "SELECT campaign.id, customer.currency_code, segments.ad_network_type, metrics.impressions, metrics.clicks, " +
		"metrics.cost_micros, metrics.conversions FROM campaign WHERE segments.date BETWEEN '2026-11-20' AND '2026-12-19' " +
		"AND campaign.id IN (555) ORDER BY metrics.impressions DESC LIMIT 51"
	if q[1] != want {
		t.Errorf("query = %s\nwant %s", q[1], want)
	}
	for _, s := range seen() {
		if strings.Contains(s, ":mutate") {
			t.Errorf("a read issued a mutate: %s", s)
		}
	}
}

// Networks with equal impressions are published in network order, whatever order Google used.
func TestGetResultsByChannel_BreaksImpressionTiesByNetwork(t *testing.T) {
	srv, _, _ := resultsByChannelServer(t, liveCampaignOfType("PERFORMANCE_MAX"), []json.RawMessage{
		networkRow("555", "YOUTUBE", 9), networkRow("555", "SEARCH", 0), networkRow("555", "GMAIL", 0), networkRow("555", "CONTENT", 0),
	})
	got, err := newAccountsTestClient(t, srv).GetResultsByChannel(context.Background(), "555", searchTermsWindow)
	if err != nil {
		t.Fatalf("GetResultsByChannel: %v", err)
	}
	var order []string
	for _, r := range got.Rows {
		order = append(order, r.Network)
	}
	if strings.Join(order, ",") != "YOUTUBE,CONTENT,GMAIL,SEARCH" {
		t.Errorf("order = %v, want YOUTUBE then the ties by network", order)
	}
}

func TestGetResultsByChannel_DemandGenIsRead(t *testing.T) {
	srv, _, _ := resultsByChannelServer(t, liveCampaignOfType("DEMAND_GEN"), []json.RawMessage{networkRow("555", "DISCOVER", 5), networkRow("555", "GMAIL", 4)})
	got, err := newAccountsTestClient(t, srv).GetResultsByChannel(context.Background(), "555", searchTermsWindow)
	if err != nil || got.CampaignType != "DEMAND_GEN" || len(got.Rows) != 2 || got.Rows[1].Label != "Gmail" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestGetResultsByChannel_RefusesOtherCampaignTypesBeforeTheRead(t *testing.T) {
	for _, channel := range []string{"SEARCH", "DISPLAY", "VIDEO"} {
		srv, queries, _ := resultsByChannelServer(t, liveCampaignOfType(channel), []json.RawMessage{networkRow("555", "SEARCH", 5)})
		_, err := newAccountsTestClient(t, srv).GetResultsByChannel(context.Background(), "555", searchTermsWindow)
		if !errors.Is(err, ErrResultsByChannelCampaignType) {
			t.Errorf("%s: err = %v, want ErrResultsByChannelCampaignType", channel, err)
		}
		if n := len(queries()); n != 1 {
			t.Errorf("%s: queries = %d, want only the campaign check", channel, n)
		}
	}
}

func TestGetResultsByChannel_AbsentCampaignIsNil(t *testing.T) {
	srv, queries, _ := resultsByChannelServer(t, []json.RawMessage{}, nil)
	got, err := newAccountsTestClient(t, srv).GetResultsByChannel(context.Background(), "555", searchTermsWindow)
	if err != nil || got != nil {
		t.Fatalf("got %+v, %v; want nil, nil", got, err)
	}
	if n := len(queries()); n != 1 {
		t.Errorf("queries = %d, want only the campaign check", n)
	}
}

func TestGetResultsByChannel_RefusesUntrustedRows(t *testing.T) {
	tooMany := make([]json.RawMessage, 0, maxResultsByChannelRows+1)
	for i := range maxResultsByChannelRows + 1 {
		tooMany = append(tooMany, networkRow("555", fmt.Sprintf("N%d", i), 1))
	}
	for _, tc := range []struct {
		name string
		camp []json.RawMessage
		rows []json.RawMessage
		want string
	}{
		{"no channel type", []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"}}`)}, nil, "no advertising channel type"},
		{"another campaign", nil, []json.RawMessage{networkRow("555", "SEARCH", 5), networkRow("999", "YOUTUBE", 4)}, "outside the requested campaign scope"},
		{"same network twice", nil, []json.RawMessage{networkRow("555", "SEARCH", 5), networkRow("555", "SEARCH", 4)}, "repeats a network"},
		{"absent and explicit UNSPECIFIED", nil, []json.RawMessage{networkRow("555", "", 5), networkRow("555", "UNSPECIFIED", 4)}, "repeats a network"},
		{"negative metric", nil, []json.RawMessage{networkRow("555", "SEARCH", -1)}, "negative metric"},
		{"too many rows", nil, tooMany, "refusing to trust"},
		{"duplicate key", nil, []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"},"campaign":{"id":"555"}}`)}, "same JSON key twice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			camp := tc.camp
			if camp == nil {
				camp = liveCampaignOfType("PERFORMANCE_MAX")
			}
			srv, _, _ := resultsByChannelServer(t, camp, tc.rows)
			_, err := newAccountsTestClient(t, srv).GetResultsByChannel(context.Background(), "555", searchTermsWindow)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestGetResultsByChannel_MixedCurrencyIsAbsent(t *testing.T) {
	eur := json.RawMessage(strings.Replace(string(networkRow("555", "YOUTUBE", 4)), "USD", "EUR", 1))
	srv, _, _ := resultsByChannelServer(t, liveCampaignOfType("PERFORMANCE_MAX"), []json.RawMessage{networkRow("555", "SEARCH", 5), eur})
	got, err := newAccountsTestClient(t, srv).GetResultsByChannel(context.Background(), "555", searchTermsWindow)
	if err != nil || got.Currency != "" {
		t.Fatalf("currency = %v, err = %v; want absent when rows disagree", got, err)
	}
}

func TestGetResultsByChannel_RefusesBeforeContactingGoogle(t *testing.T) {
	for _, id := range []string{"", "007", "12a", "0"} {
		srv, queries, _ := resultsByChannelServer(t, liveCampaignOfType("PERFORMANCE_MAX"), nil)
		if _, err := newAccountsTestClient(t, srv).GetResultsByChannel(context.Background(), id, searchTermsWindow); err == nil {
			t.Errorf("id %q accepted", id)
		}
		if n := len(queries()); n != 0 {
			t.Errorf("id %q: %d queries sent, want 0", id, n)
		}
	}
	srv, queries, _ := resultsByChannelServer(t, liveCampaignOfType("PERFORMANCE_MAX"), nil)
	if _, err := newAccountsTestClient(t, srv).GetResultsByChannel(context.Background(), "555", model.MonitorWindow{}); err == nil {
		t.Error("an empty window was accepted")
	}
	if n := len(queries()); n != 0 {
		t.Errorf("empty window: %d queries sent, want 0", n)
	}
}
