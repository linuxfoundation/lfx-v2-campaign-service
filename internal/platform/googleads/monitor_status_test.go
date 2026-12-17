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
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// statusMonitorServer answers the primary status query (#814) with statusBody and the Search
// impression share query (#817) with shareBody — either with a 400 when its body is "", and by
// blocking until the request is abandoned when it is stallBody — the metrics query (segments.date)
// with metricsBody, and anything else with attributesBody, recording every query it saw.
func statusMonitorServer(t *testing.T, metricsBody, attributesBody, shareBody string, statusBody ...string) (*Client, func() []string) {
	t.Helper()
	status := statusMonitorStatuses
	if len(statusBody) > 0 {
		status = statusBody[0]
	}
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
		queries = append(queries, req.Query)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		answer := func(body string) {
			switch body {
			case "":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"code":400,"message":"refused"}}`)
			case stallBody:
				<-r.Context().Done()
			default:
				_, _ = io.WriteString(w, body)
			}
		}
		switch {
		case strings.Contains(req.Query, "campaign.primary_status"):
			answer(status)
		case strings.Contains(req.Query, "metrics.search_impression_share"):
			answer(shareBody)
		case strings.Contains(req.Query, "segments.date"):
			_, _ = io.WriteString(w, metricsBody)
		default:
			_, _ = io.WriteString(w, attributesBody)
		}
	}))
	t.Cleanup(apiSrv.Close)
	c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL))
	return c, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), queries...)
	}
}

// stallBody makes statusMonitorServer hold an optional query open until the client gives up.
const stallBody = "<stall>"

// statusMonitorStatuses is the primary status query's default answer for statusMonitorMetrics.
const statusMonitorStatuses = `{"results":[
	{"campaign":{"id":"111","primaryStatus":"LIMITED","primaryStatusReasons":["BUDGET_CONSTRAINED"," "]}},
	{"campaign":{"id":"222","primaryStatus":"SOMETHING_NEW"}}]}`

const statusMonitorMetrics = `{"results":[
	{"campaign":{"id":"111","name":"Search","status":"ENABLED","advertisingChannelType":"SEARCH"},
		"campaignBudget":{"amountMicros":"5000000"},
		"metrics":{"impressions":"100","clicks":"4","costMicros":"2500000","conversions":2,"conversionsValue":150.5}},
	{"campaign":{"id":"222","name":"Display","status":"ENABLED","advertisingChannelType":"DISPLAY"},
		"campaignBudget":{"amountMicros":"5000000"},
		"metrics":{"impressions":"900","clicks":"3","costMicros":"1000000"}}]}`

// #814/#818: the monitor select reads metrics.conversions_value, and campaign.primary_status and
// its reasons come from a query of their own; a status outside the v23 enum reads UNKNOWN, blank
// reasons are dropped, and a row with no conversions_value keeps it nil rather than 0.
func TestListAccountCampaigns_ReadsPrimaryStatusAndConversionValue(t *testing.T) {
	c, queries := statusMonitorServer(t, statusMonitorMetrics, `{"results":[]}`, `{"results":[]}`)
	rows, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2: %+v", len(rows), rows)
	}
	search, display := rows[0], rows[1]
	if search.PrimaryStatus != "LIMITED" || len(search.PrimaryStatusReasons) != 1 || search.PrimaryStatusReasons[0] != "BUDGET_CONSTRAINED" {
		t.Errorf("search row status = %q %q, want LIMITED [BUDGET_CONSTRAINED]", search.PrimaryStatus, search.PrimaryStatusReasons)
	}
	if search.ConversionValue == nil || *search.ConversionValue != 150.5 {
		t.Errorf("search row ConversionValue = %v, want 150.5", search.ConversionValue)
	}
	if display.PrimaryStatus != "UNKNOWN" || display.PrimaryStatusReasons != nil {
		t.Errorf("display row status = %q %q, want UNKNOWN and no reasons", display.PrimaryStatus, display.PrimaryStatusReasons)
	}
	if display.ConversionValue != nil {
		t.Errorf("display row ConversionValue = %v, want nil: absent is not a measured 0", *display.ConversionValue)
	}
	q := queries()[0]
	if !strings.Contains(q, "metrics.conversions_value") {
		t.Errorf("monitor query %q, want it to select metrics.conversions_value", q)
	}
	if strings.Contains(q, "search_impression_share") || strings.Contains(q, "primary_status") {
		t.Errorf("monitor query %q selects an optional field the monitor must not depend on", q)
	}
	var status []string
	for _, q := range queries() {
		if strings.Contains(q, "campaign.primary_status") {
			status = append(status, q)
		}
	}
	if len(status) != 1 || strings.Contains(status[0], "segments.date") || strings.Contains(status[0], "metrics.") ||
		!strings.Contains(status[0], "campaign.id IN (111, 222)") {
		t.Errorf("status queries = %q, want one attribute-only query naming 111 and 222", status)
	}
}

// #817: impression share is read by a query of its own, for the SEARCH campaigns only, over the
// same window, and set on the SEARCH row alone; a share outside 0–1 is dropped.
func TestListAccountCampaigns_ReadsSearchImpressionShareSeparately(t *testing.T) {
	c, queries := statusMonitorServer(t, statusMonitorMetrics, `{"results":[]}`,
		`{"results":[{"campaign":{"id":"111"},"metrics":{"searchImpressionShare":0.62,
			"searchBudgetLostImpressionShare":0.21,"searchRankLostImpressionShare":1.7}}]}`)
	rows, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	search, display := rows[0], rows[1]
	if search.SearchImpressionShare == nil || *search.SearchImpressionShare != 0.62 ||
		search.SearchBudgetLostImpressionShare == nil || *search.SearchBudgetLostImpressionShare != 0.21 {
		t.Errorf("search row shares = %v / %v, want 0.62 / 0.21", search.SearchImpressionShare, search.SearchBudgetLostImpressionShare)
	}
	if search.SearchRankLostImpressionShare != nil {
		t.Errorf("rank-lost share 1.7 kept as %v, want nil: not a share", *search.SearchRankLostImpressionShare)
	}
	if display.SearchImpressionShare != nil || display.SearchBudgetLostImpressionShare != nil || display.SearchRankLostImpressionShare != nil {
		t.Errorf("display row carries a Search impression share: %+v", display)
	}
	var share string
	for _, q := range queries() {
		if strings.Contains(q, "search_impression_share") {
			if share != "" {
				t.Fatalf("made more than one impression share query: %q", queries())
			}
			share = q
		}
	}
	for _, want := range []string{"campaign.advertising_channel_type = 'SEARCH'", "campaign.id IN (111)", "segments.date BETWEEN"} {
		if !strings.Contains(share, want) {
			t.Errorf("impression share query %q, want %s", share, want)
		}
	}
	if strings.Contains(share, "222") {
		t.Errorf("impression share query %q names the DISPLAY campaign", share)
	}
}

// #817: a failed impression share read costs only the shares, never the monitor; and no query is
// made when no campaign is SEARCH.
func TestListAccountCampaigns_ImpressionShareIsBestEffort(t *testing.T) {
	c, _ := statusMonitorServer(t, statusMonitorMetrics, `{"results":[]}`, "")
	rows, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7)
	if err != nil {
		t.Fatalf("ListAccountCampaigns failed with the impression share read: %v", err)
	}
	if len(rows) != 2 || rows[0].SearchImpressionShare != nil || rows[0].Impressions != 100 {
		t.Errorf("rows = %+v, want both rows, metrics intact, shares nil", rows)
	}

	displayOnly := `{"results":[{"campaign":{"id":"222","name":"Display","status":"ENABLED","advertisingChannelType":"DISPLAY"},
		"campaignBudget":{"amountMicros":"5000000"},"metrics":{"impressions":"900"}}]}`
	c, queries := statusMonitorServer(t, displayOnly, `{"results":[]}`, `{"results":[]}`)
	if _, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7); err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	for _, q := range queries() {
		if strings.Contains(q, "search_impression_share") {
			t.Errorf("made an impression share query with no SEARCH campaign: %q", q)
		}
	}
}

// #818: the account-wide totals read selects conversions_value and sums it; absent stays nil.
func TestReadAccountDeliveryTotals_ConversionValue(t *testing.T) {
	window := model.NewMonitorWindow(time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC), 7)
	for _, tc := range []struct {
		name string
		body string
		want *float64
	}{
		{"summed", `{"results":[{"metrics":{"impressions":"1","conversionsValue":10.5}},{"metrics":{"impressions":"1","conversionsValue":2}}]}`, floatPtrForTest(12.5)},
		{"absent", `{"results":[{"metrics":{"impressions":"1"}}]}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, queries := statusMonitorServer(t, tc.body, tc.body, tc.body)
			totals, err := c.ReadAccountDeliveryTotals(context.Background(), "1234567890", window)
			if err != nil {
				t.Fatalf("ReadAccountDeliveryTotals: %v", err)
			}
			if (tc.want == nil) != (totals.ConversionValue == nil) || (tc.want != nil && *tc.want != *totals.ConversionValue) {
				t.Errorf("ConversionValue = %v, want %v", totals.ConversionValue, tc.want)
			}
			if q := queries()[0]; !strings.Contains(q, "metrics.conversions_value FROM customer") {
				t.Errorf("totals query %q, want it to select metrics.conversions_value", q)
			}
		})
	}
}

func floatPtrForTest(v float64) *float64 { return &v }

// #817 on the project-scoped read: ListAccountCampaignsIn makes the same share query, for its
// SEARCH campaigns only, and sets the share on the SEARCH row alone.
func TestListAccountCampaignsIn_ReadsSearchImpressionShare(t *testing.T) {
	c, queries := statusMonitorServer(t, statusMonitorMetrics, `{"results":[]}`,
		`{"results":[{"campaign":{"id":"111"},"metrics":{"searchImpressionShare":0.4}}]}`)
	rows, err := c.ListAccountCampaignsIn(context.Background(), "1234567890", 7, map[string]bool{"111": true, "222": true})
	if err != nil {
		t.Fatalf("ListAccountCampaignsIn: %v", err)
	}
	if len(rows) != 2 || rows[0].SearchImpressionShare == nil || *rows[0].SearchImpressionShare != 0.4 || rows[1].SearchImpressionShare != nil {
		t.Errorf("rows = %+v, want share 0.4 on SEARCH 111 and none on DISPLAY 222", rows)
	}
	var share []string
	for _, q := range queries() {
		if strings.Contains(q, "search_impression_share") {
			share = append(share, q)
		}
	}
	if len(share) != 1 || !strings.Contains(share[0], "campaign.id IN (111)") {
		t.Errorf("share queries = %q, want exactly one naming only 111", share)
	}
}

// #817: a campaign Google returns two share rows for keeps no share — one row's figure would be a
// guess about which.
func TestListAccountCampaigns_DuplicateShareRowsLeaveSharesAbsent(t *testing.T) {
	c, _ := statusMonitorServer(t, statusMonitorMetrics, `{"results":[]}`,
		`{"results":[{"campaign":{"id":"111"},"metrics":{"searchImpressionShare":0.4}},
			{"campaign":{"id":"111"},"metrics":{"searchImpressionShare":0.5}}]}`)
	rows, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	if rows[0].SearchImpressionShare != nil {
		t.Errorf("share = %v, want nil for a campaign with two share rows", *rows[0].SearchImpressionShare)
	}
}

// #814: a refused primary status query costs only the status, never the monitor read.
func TestListAccountCampaigns_PrimaryStatusIsFailSoft(t *testing.T) {
	c, _ := statusMonitorServer(t, statusMonitorMetrics, `{"results":[]}`, `{"results":[]}`, "")
	rows, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7)
	if err != nil {
		t.Fatalf("ListAccountCampaigns failed with the primary status read: %v", err)
	}
	if len(rows) != 2 || rows[0].PrimaryStatus != "" || rows[0].Impressions != 100 || rows[0].ConversionValue == nil {
		t.Errorf("rows = %+v, want both rows with their metrics and no status", rows)
	}
}

// The optional queries each get a short deadline of their own (review of #817): a stalled one
// must not use up the caller's deadline, which the account totals read that follows shares.
func TestListAccountCampaigns_OptionalQueriesCannotStarveTheCaller(t *testing.T) {
	c, _ := statusMonitorServer(t, statusMonitorMetrics, `{"results":[]}`, stallBody, stallBody)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	start := time.Now()
	rows, err := c.ListAccountCampaigns(ctx, "1234567890", 7)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %+v, want 2", rows)
	}
	if elapsed := time.Since(start); elapsed > 2500*time.Millisecond || ctx.Err() != nil {
		t.Errorf("read took %v of a 4s deadline (ctx err %v): the stalled optional queries took time the totals read needs", elapsed, ctx.Err())
	}
}
