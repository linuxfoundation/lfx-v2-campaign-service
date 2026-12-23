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

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// conversionsByActionServer answers the campaign check with campRows, the per-action query with
// actionRows and the view-through query with vtRows, routing on the selected columns, and records
// every query and request it sees.
func conversionsByActionServer(t *testing.T, campRows, actionRows, vtRows []json.RawMessage) (*httptest.Server, func() []string, func() []string) {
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
		case strings.Contains(req.Query, "segments.conversion_action"):
			rows = actionRows
		case strings.Contains(req.Query, "view_through_conversions"):
			rows = vtRows
		case strings.Contains(req.Query, "campaign.status IN"):
			rows = campRows
		}
		if rows == nil {
			rows = []json.RawMessage{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(searchResponse{Results: rows})
	}))
	t.Cleanup(srv.Close)
	return srv,
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), queries...) },
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), seen...) }
}

// actionRow builds one per-action row under the test client's customer.
func actionRow(campaignID, actionID, name string, conversions float64) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"campaign":{"id":%q},"customer":{"currencyCode":"USD"},`+
		`"segments":{"conversionAction":"customers/1234567890/conversionActions/%s","conversionActionName":%q},`+
		`"metrics":{"conversions":%v,"allConversions":%v,"conversionsValue":100}}`,
		campaignID, actionID, name, conversions, conversions+1))
}

var viewThrough555 = []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"},"metrics":{"viewThroughConversions":"7"}}`)}

func TestGetConversionsByAction_ReadsActionsAndViewThrough(t *testing.T) {
	srv, queries, seen := conversionsByActionServer(t, liveCampaign555, []json.RawMessage{
		actionRow("555", "42", "Registration", 3),
		actionRow("555", "9", "Page view", 1),
		actionRow("555", "8", "Sign-up", 1),
	}, viewThrough555)
	got, err := newAccountsTestClient(t, srv).GetConversionsByAction(context.Background(), "555", searchTermsWindow)
	if err != nil {
		t.Fatalf("GetConversionsByAction: %v", err)
	}
	if len(got.Rows) != 3 || got.Truncated || got.Currency != "USD" || got.ViewThroughConversions != 7 {
		t.Fatalf("got %+v", got)
	}
	r := got.Rows[0]
	if r.ConversionActionID != "42" || r.Name != "Registration" || r.Conversions != 3 || r.AllConversions != 4 || r.ConversionsValue != 100 {
		t.Errorf("first row = %+v", r)
	}
	if got.Rows[1].ConversionActionID != "8" || got.Rows[2].ConversionActionID != "9" {
		t.Errorf("ties not ordered by id: %+v", got.Rows)
	}

	q := queries()
	if len(q) != 3 {
		t.Fatalf("queries = %d, want 3", len(q))
	}
	if !strings.Contains(q[0], "FROM campaign WHERE campaign.id IN (555) AND campaign.status IN ('ENABLED', 'PAUSED')") {
		t.Errorf("campaign check = %s", q[0])
	}
	for _, want := range []string{
		"segments.conversion_action,", "segments.conversion_action_name", "metrics.all_conversions", "metrics.conversions_value",
		"segments.date BETWEEN '2026-11-20' AND '2026-12-19'", "campaign.id IN (555)",
		"customer.conversion_tracking_setting.google_ads_conversion_customer",
		"ORDER BY metrics.conversions DESC, metrics.all_conversions DESC",
		fmt.Sprintf("LIMIT %d", maxConversionsByActionRows+1),
	} {
		if !strings.Contains(q[1], want) {
			t.Errorf("action query missing %q: %s", want, q[1])
		}
	}
	if strings.Contains(q[1], "view_through") || !strings.Contains(q[2], "metrics.view_through_conversions") ||
		strings.Contains(q[2], "segments.conversion_action") || !strings.Contains(q[2], "campaign.id IN (555)") {
		t.Errorf("view-through must be its own unsegmented query: %s | %s", q[1], q[2])
	}
	for _, s := range seen() {
		if strings.Contains(s, ":mutate") {
			t.Errorf("a read issued a mutate: %s", s)
		}
	}
}

func TestGetConversionsByAction_NoActivityIsEmpty(t *testing.T) {
	srv, _, _ := conversionsByActionServer(t, liveCampaign555, nil, nil)
	got, err := newAccountsTestClient(t, srv).GetConversionsByAction(context.Background(), "555", searchTermsWindow)
	if err != nil || len(got.Rows) != 0 || got.ViewThroughConversions != 0 || got.Currency != "" {
		t.Fatalf("got %+v, %v; want an empty read", got, err)
	}
}

func TestGetConversionsByAction_AbsentCampaignIsNil(t *testing.T) {
	srv, queries, _ := conversionsByActionServer(t, []json.RawMessage{}, nil, nil)
	got, err := newAccountsTestClient(t, srv).GetConversionsByAction(context.Background(), "555", searchTermsWindow)
	if err != nil || got != nil {
		t.Fatalf("got %+v, %v; want nil, nil for a campaign Google no longer holds live", got, err)
	}
	if n := len(queries()); n != 1 {
		t.Errorf("queries = %d, want only the campaign check", n)
	}
}

func TestGetConversionsByAction_RefusesUntrustedRows(t *testing.T) {
	ok := actionRow("555", "42", "a", 1)
	for _, tc := range []struct {
		name    string
		actions []json.RawMessage
		vt      []json.RawMessage
		want    string
	}{
		{"another campaign", []json.RawMessage{ok, actionRow("999", "43", "b", 1)}, nil, "outside the requested campaign scope"},
		{"same action twice", []json.RawMessage{ok, actionRow("555", "42", "a", 1)}, nil, "repeats a conversion action"},
		{"another customer's action", []json.RawMessage{json.RawMessage(strings.Replace(string(ok), "customers/1234567890", "customers/999", 1))}, nil, "no canonical conversion action"},
		{"an action of a customer other than the tracking owner", []json.RawMessage{managerActionRow("555", "888", "42")}, nil, "no canonical conversion action"},
		{"same action id under both owners", []json.RawMessage{ok, managerActionRow("555", "777", "42")}, nil, "repeats a conversion action"},
		{"non-canonical action", []json.RawMessage{actionRow("555", "007", "a", 1)}, nil, "no canonical conversion action"},
		{"no action", []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"},"metrics":{"conversions":1}}`)}, nil, "no canonical conversion action"},
		{"negative conversions", []json.RawMessage{actionRow("555", "42", "a", -2)}, nil, "not a usable figure"},
		{"duplicate key", []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"},"campaign":{"id":"555"}}`)}, nil, "same JSON key twice"},
		{"two view-through rows", []json.RawMessage{ok}, append(append([]json.RawMessage{}, viewThrough555...), viewThrough555...), "at most 1 view-through row"},
		{"foreign view-through row", []json.RawMessage{ok}, []json.RawMessage{json.RawMessage(`{"campaign":{"id":"999"},"metrics":{"viewThroughConversions":"1"}}`)}, "outside the requested campaign scope"},
		{"negative view-through", []json.RawMessage{ok}, []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"},"metrics":{"viewThroughConversions":"-1"}}`)}, "not a usable count"},
		{"unparseable view-through", []json.RawMessage{ok}, []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"},"metrics":{"viewThroughConversions":"x"}}`)}, "not a usable count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := conversionsByActionServer(t, liveCampaign555, tc.actions, tc.vt)
			_, err := newAccountsTestClient(t, srv).GetConversionsByAction(context.Background(), "555", searchTermsWindow)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// managerActionRow builds one per-action row whose action belongs to customers/<owner> while the
// row names customers/777 as the conversion-tracking owner (cross-account conversion tracking).
func managerActionRow(campaignID, owner, actionID string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"campaign":{"id":%q},"customer":{"currencyCode":"USD",`+
		`"conversionTrackingSetting":{"googleAdsConversionCustomer":"customers/777"}},`+
		`"segments":{"conversionAction":"customers/%s/conversionActions/%s","conversionActionName":"Manager goal"},`+
		`"metrics":{"conversions":2,"allConversions":2,"conversionsValue":0}}`, campaignID, owner, actionID))
}

func TestGetConversionsByAction_AcceptsTheConversionTrackingOwnersActions(t *testing.T) {
	srv, _, _ := conversionsByActionServer(t, liveCampaign555, []json.RawMessage{
		managerActionRow("555", "777", "42"), actionRow("555", "9", "Own", 1),
	}, nil)
	got, err := newAccountsTestClient(t, srv).GetConversionsByAction(context.Background(), "555", searchTermsWindow)
	if err != nil {
		t.Fatalf("GetConversionsByAction: %v", err)
	}
	if len(got.Rows) != 2 || got.Rows[0].ConversionActionID != "42" || got.Rows[1].ConversionActionID != "9" {
		t.Errorf("rows = %+v, want the manager-owned action and the customer's own", got.Rows)
	}
}

func TestGetConversionsByAction_TieAtTheCutOffKeepsThePublishedOrder(t *testing.T) {
	// 101 actions tied on conversions; the probe row has the most all conversions, so it is kept
	// and the action that sorts last is the one dropped.
	rows := make([]json.RawMessage, 0, maxConversionsByActionRows+1)
	for i := range maxConversionsByActionRows + 1 {
		all := 5
		if i == maxConversionsByActionRows {
			all = 9
		}
		rows = append(rows, json.RawMessage(fmt.Sprintf(`{"campaign":{"id":"555"},"customer":{"currencyCode":"USD"},`+
			`"segments":{"conversionAction":"customers/1234567890/conversionActions/%d"},`+
			`"metrics":{"conversions":5,"allConversions":%d}}`, 1000+i, all)))
	}
	srv, _, _ := conversionsByActionServer(t, liveCampaign555, rows, nil)
	got, err := newAccountsTestClient(t, srv).GetConversionsByAction(context.Background(), "555", searchTermsWindow)
	if err != nil {
		t.Fatalf("GetConversionsByAction: %v", err)
	}
	if len(got.Rows) != maxConversionsByActionRows || !got.Truncated {
		t.Fatalf("rows = %d truncated = %v", len(got.Rows), got.Truncated)
	}
	if first, last := got.Rows[0].ConversionActionID, got.Rows[len(got.Rows)-1].ConversionActionID; first != "1100" || last != "1098" {
		t.Errorf("first = %s last = %s, want 1100 kept first and 1099 dropped", first, last)
	}
}

func TestGetConversionsByAction_TruncatesButChecksTheProbeRow(t *testing.T) {
	rows := make([]json.RawMessage, 0, maxConversionsByActionRows+1)
	for i := range maxConversionsByActionRows + 1 {
		rows = append(rows, actionRow("555", fmt.Sprint(1000+i), "a", float64(500-i)))
	}
	srv, _, _ := conversionsByActionServer(t, liveCampaign555, rows, nil)
	got, err := newAccountsTestClient(t, srv).GetConversionsByAction(context.Background(), "555", searchTermsWindow)
	if err != nil {
		t.Fatalf("GetConversionsByAction: %v", err)
	}
	if len(got.Rows) != maxConversionsByActionRows || !got.Truncated {
		t.Errorf("rows = %d truncated = %v, want %d true", len(got.Rows), got.Truncated, maxConversionsByActionRows)
	}

	rows[maxConversionsByActionRows] = actionRow("999", "1", "foreign", 0)
	srv2, _, _ := conversionsByActionServer(t, liveCampaign555, rows, nil)
	if _, err := newAccountsTestClient(t, srv2).GetConversionsByAction(context.Background(), "555", searchTermsWindow); err == nil {
		t.Fatal("a foreign probe row was accepted; the probe must be scope-checked too")
	}
}

func TestGetConversionsByAction_RefusesBeforeContactingGoogle(t *testing.T) {
	for _, id := range []string{"", "007", "12a", "0"} {
		srv, queries, _ := conversionsByActionServer(t, liveCampaign555, nil, nil)
		if _, err := newAccountsTestClient(t, srv).GetConversionsByAction(context.Background(), id, searchTermsWindow); err == nil {
			t.Errorf("id %q accepted", id)
		}
		if n := len(queries()); n != 0 {
			t.Errorf("id %q: %d queries sent, want 0", id, n)
		}
	}
	srv, queries, _ := conversionsByActionServer(t, liveCampaign555, nil, nil)
	if _, err := newAccountsTestClient(t, srv).GetConversionsByAction(context.Background(), "555", model.MonitorWindow{}); err == nil {
		t.Error("an empty window was accepted")
	}
	if n := len(queries()); n != 0 {
		t.Errorf("empty window: %d queries sent, want 0", n)
	}
}
