// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// scopedMonitorServer answers the metrics query (the one with a segments.date window) with
// metricsBody and the attribute-only query with attributesBody, recording every query it saw
// except the three optional enrichment queries — Search impression share (#817), primary status
// (#814) and flight dates (#932, TestListAccountCampaigns_ReadsCampaignFlight): the tests here count the metrics and attribute queries. TestListAccountCampaignsIn_ReadsSearchImpressionShare (monitor_status_test.go) covers
// the share query on this scoped path, and TestListAccountCampaigns_ReadsSearchImpressionShareSeparately
// on the account path; monitor_status_test.go also covers the primary status query.
func scopedMonitorServer(t *testing.T, metricsBody, attributesBody string) (*Client, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var queries []string
	tokenSrv := httptest.NewServer(http.HandlerFunc(tokenHandler))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(b, &req)
		mu.Lock()
		if !strings.Contains(req.Query, "metrics.search_impression_share") && !strings.Contains(req.Query, "campaign.primary_status") &&
			!strings.Contains(req.Query, "campaign.start_date_time") {
			queries = append(queries, req.Query)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "segments.date") {
			_, _ = io.WriteString(w, metricsBody)
			return
		}
		_, _ = io.WriteString(w, attributesBody)
	}))
	t.Cleanup(apiSrv.Close)
	c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL))
	return c, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), queries...)
	}
}

// A recorded campaign that has not served in the window, as every campaign this service creates
// starts out (PAUSED), is returned with zero metrics rather than dropped (#744). A served one keeps
// its metrics, and an id that is not all digits never reaches the GAQL string.
func TestListAccountCampaignsIn_ReturnsUnservedRecordedCampaigns(t *testing.T) {
	c, queries := scopedMonitorServer(t,
		`{"results":[{"customer":{"currencyCode":"USD"},
			"campaign":{"id":"111","name":"Served","status":"ENABLED","advertisingChannelType":"SEARCH"},
			"campaignBudget":{"amountMicros":"5000000"},
			"metrics":{"impressions":"100","clicks":"4","costMicros":"2500000","conversions":1}}]}`,
		`{"results":[
			{"customer":{"currencyCode":"USD"},"campaign":{"id":"111","name":"Served","status":"ENABLED","advertisingChannelType":"SEARCH"},"campaignBudget":{"amountMicros":"5000000"}},
			{"customer":{"currencyCode":"USD"},"campaign":{"id":"222","name":"Paused at create","status":"PAUSED","advertisingChannelType":"DISPLAY"},"campaignBudget":{"amountMicros":"60000000"}}]}`)

	rows, err := c.ListAccountCampaignsIn(context.Background(), "1234567890", 30,
		map[string]bool{"222": true, "111": true, "1 OR 1=1": true, "0111": true, "333": false})
	if err != nil {
		t.Fatalf("ListAccountCampaignsIn: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2: %+v", len(rows), rows)
	}
	if rows[0].CampaignID != "111" || rows[0].Impressions != 100 || rows[0].SpendUSD != 2.5 || rows[0].Conversions == nil {
		t.Errorf("served row = %+v, want campaign 111 with its metrics", rows[0])
	}
	unserved := rows[1]
	if unserved.CampaignID != "222" || unserved.Status != "PAUSED" || unserved.BudgetDailyUSD != 60 || unserved.CurrencyCode != "USD" {
		t.Errorf("unserved row = %+v, want campaign 222, PAUSED, 60/day in USD", unserved)
	}
	if unserved.Impressions != 0 || unserved.Clicks != 0 || unserved.SpendUSD != 0 || unserved.Conversions != nil || unserved.FetchFailed {
		t.Errorf("unserved row = %+v, want zero metrics, nil conversions and not FetchFailed", unserved)
	}

	got := queries()
	if len(got) != 2 {
		t.Fatalf("made %d queries, want 2 (metrics, then attributes): %q", len(got), got)
	}
	for _, q := range got {
		if !strings.Contains(q, "campaign.id IN (111, 222)") {
			t.Errorf("query %q, want it limited to campaign.id IN (111, 222)", q)
		}
		if strings.Contains(q, "1=1") || strings.Contains(q, "333") || strings.Contains(q, "0111") {
			t.Errorf("query %q carries an id it must not", q)
		}
		if strings.Contains(q, "metrics.impressions > 0") {
			t.Errorf("query %q still filters on impressions, which hides unserved campaigns", q)
		}
		if !strings.Contains(q, "campaign.status IN ('ENABLED', 'PAUSED')") {
			t.Errorf("query %q, want the account read's status filter", q)
		}
	}
	if strings.Contains(got[1], "segments.date") || strings.Contains(got[1], "metrics.") {
		t.Errorf("attribute query %q, want no date segment and no metrics", got[1])
	}
}

// When every campaign in scope served, the attribute query is not made.
func TestListAccountCampaignsIn_AllServedMakesOneQuery(t *testing.T) {
	c, queries := scopedMonitorServer(t,
		`{"results":[{"campaign":{"id":"111","name":"Served","status":"ENABLED","advertisingChannelType":"SEARCH"},
			"campaignBudget":{"amountMicros":"5000000"},"metrics":{"impressions":"100","clicks":"4","costMicros":"2500000"}}]}`,
		`{"results":[]}`)

	rows, err := c.ListAccountCampaignsIn(context.Background(), "1234567890", 7, map[string]bool{"111": true})
	if err != nil {
		t.Fatalf("ListAccountCampaignsIn: %v", err)
	}
	if len(rows) != 1 || len(queries()) != 1 {
		t.Errorf("rows = %+v, queries = %q; want one row from one query", rows, queries())
	}
}

// An empty scope, or one with no usable id, reads nothing and makes no upstream call.
func TestListAccountCampaignsIn_EmptyScopeMakesNoCall(t *testing.T) {
	c, queries := scopedMonitorServer(t, `{"results":[]}`, `{"results":[]}`)
	for _, scope := range []map[string]bool{nil, {}, {"abc": true}, {"": true}, {"0": true}} {
		rows, err := c.ListAccountCampaignsIn(context.Background(), "1234567890", 7, scope)
		if err != nil || rows == nil || len(rows) != 0 {
			t.Errorf("scope %v: rows = %#v, err = %v; want an empty non-nil slice", scope, rows, err)
		}
	}
	if got := queries(); len(got) != 0 {
		t.Errorf("made queries %q, want none", got)
	}
}

// #751: the account read returns every ENABLED campaign on the customer, served in the window or
// not, and no PAUSED one. An enabled campaign with no delivery comes back from the attribute-only
// query with zero metrics; neither query filters on impressions or admits PAUSED.
func TestListAccountCampaigns_ReturnsEnabledCampaignsThatHaveNotServed(t *testing.T) {
	c, queries := scopedMonitorServer(t,
		`{"results":[{"customer":{"currencyCode":"USD"},
			"campaign":{"id":"111","name":"Served","status":"ENABLED","advertisingChannelType":"SEARCH"},
			"campaignBudget":{"amountMicros":"5000000"},
			"metrics":{"impressions":"100","clicks":"4","costMicros":"2500000","conversions":1}}]}`,
		`{"results":[
			{"customer":{"currencyCode":"USD"},"campaign":{"id":"111","name":"Served","status":"ENABLED","advertisingChannelType":"SEARCH"},"campaignBudget":{"amountMicros":"5000000"}},
			{"customer":{"currencyCode":"USD"},"campaign":{"id":"222","name":"Enabled, not served","status":"ENABLED","advertisingChannelType":"DISPLAY"},"campaignBudget":{"amountMicros":"60000000"}}]}`)

	rows, err := c.ListAccountCampaigns(context.Background(), "1234567890", 30)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2 (served 111 and unserved 222): %+v", len(rows), rows)
	}
	if rows[0].CampaignID != "111" || rows[0].Impressions != 100 || rows[0].Conversions == nil {
		t.Errorf("served row = %+v, want campaign 111 with its metrics", rows[0])
	}
	if r := rows[1]; r.CampaignID != "222" || r.Status != "ENABLED" || r.BudgetDailyUSD != 60 ||
		r.Impressions != 0 || r.SpendUSD != 0 || r.Conversions != nil || r.FetchFailed {
		t.Errorf("unserved row = %+v, want campaign 222, ENABLED, 60/day, zero metrics, not FetchFailed", r)
	}

	got := queries()
	if len(got) != 2 {
		t.Fatalf("made %d queries, want 2 (metrics, then attributes): %q", len(got), got)
	}
	for _, q := range got {
		if strings.Contains(q, "metrics.impressions > 0") {
			t.Errorf("query %q filters on impressions, which hides enabled campaigns that have not served", q)
		}
		if !strings.Contains(q, "campaign.status = 'ENABLED'") || strings.Contains(q, "PAUSED") {
			t.Errorf("query %q, want campaign.status = 'ENABLED' and no PAUSED", q)
		}
		// An ended campaign keeps status ENABLED; without this the attribute query returns them all.
		if !strings.Contains(q, "campaign.serving_status != 'ENDED'") {
			t.Errorf("query %q, want ended campaigns left out (campaign.serving_status != 'ENDED')", q)
		}
		if strings.Contains(q, "campaign.id IN") {
			t.Errorf("query %q is limited to ids; the account read is the whole customer", q)
		}
	}
	if strings.Contains(got[1], "segments.date") || strings.Contains(got[1], "metrics.") {
		t.Errorf("attribute query %q, want no date segment and no metrics", got[1])
	}
}
