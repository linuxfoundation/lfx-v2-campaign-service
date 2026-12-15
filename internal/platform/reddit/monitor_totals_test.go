// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"net/http"
	"testing"
)

// #784: the account-wide totals come from ONE report with no campaign filter, so they cover a
// completed or archived campaign the monitor's per-campaign reports never read.
func TestReadAccountDeliveryTotals_UnfilteredAccountReport(t *testing.T) {
	stub := &monitorStub{t: t, report: func(id string) (int, string) {
		if id != "" {
			return http.StatusBadRequest, `{}`
		}
		return http.StatusOK, `{"data":{"metrics":[` +
			`{"campaign_id":"archived1","impressions":20000,"clicks":70,"spend":486310000},` +
			`{"campaign_id":"completed2","impressions":19806,"clicks":72,"spend":483500000}]}}`
	}}
	c := newMonitorClient(t, stub, fixedRedditClock())

	got, err := c.ReadAccountDeliveryTotals(context.Background(), testAccount.AccountID, c.MonitorWindow(30))
	if err != nil {
		t.Fatalf("ReadAccountDeliveryTotals: %v", err)
	}
	if got.Spend < 969.809999 || got.Spend > 969.810001 || got.Impressions != 39806 || got.Clicks != 142 {
		t.Errorf("totals = %+v, want 969.81 / 39806 / 142", got)
	}
	if got.Conversions != nil || got.Source != AccountTotalsSourceAccountReport {
		t.Errorf("conversions=%v source=%q, want absent and %q", got.Conversions, got.Source, AccountTotalsSourceAccountReport)
	}
	reqs := stub.reportRequests()
	if len(reqs) != 1 || reqs[0].Data.Filter != "" || len(reqs[0].Data.Breakdowns) != 1 || reqs[0].Data.Breakdowns[0] != "CAMPAIGN_ID" {
		t.Errorf("report requests = %+v, want one unfiltered report broken down by CAMPAIGN_ID", reqs)
	}
}

// A row the per-campaign read would refuse fails the whole figure: a partial sum would read as the
// account's total.
func TestReadAccountDeliveryTotals_RefusesUnbelievableRow(t *testing.T) {
	stub := &monitorStub{t: t, report: func(string) (int, string) {
		return http.StatusOK, `{"data":{"metrics":[` +
			`{"campaign_id":"c1","impressions":100,"clicks":1,"spend":1000000},` +
			`{"campaign_id":"c2","impressions":null,"clicks":1,"spend":1000000}]}}`
	}}
	c := newMonitorClient(t, stub, fixedRedditClock())
	if got, err := c.ReadAccountDeliveryTotals(context.Background(), testAccount.AccountID, c.MonitorWindow(7)); err == nil {
		t.Fatalf("totals = %+v, want an error for a row with a null metric", got)
	}
}
