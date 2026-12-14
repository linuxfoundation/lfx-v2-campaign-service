// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"testing"
)

// #784: the account-wide totals are every row of the account-level Insights read, at no extra
// call, so a campaign the campaign list does not return (archived) still counts; a row that would
// not parse is counted as unmeasured.
func TestListAccountCampaignsWithTotals_SumsEveryInsightsRow(t *testing.T) {
	insights := `{"data":[` +
		`{"campaign_id":"111","impressions":"100","clicks":"4","spend":"10.00"},` +
		`{"campaign_id":"999","impressions":"300","clicks":"9","spend":"30.50"},` +
		`{"campaign_id":"998","impressions":"bad","clicks":"1","spend":"1.00"}],"paging":{}}`
	srv, _ := monitorPageResponses(t, []string{campaignPage("111", "Listed", StatusActive, false)}, []string{insights})
	c := newMonitorClient(srv)

	rows, _, totals, err := c.ListAccountCampaignsWithTotals(context.Background(), "act_123", 30)
	if err != nil {
		t.Fatalf("ListAccountCampaignsWithTotals: %v", err)
	}
	if len(rows) != 1 || rows[0].CampaignID != "111" {
		t.Fatalf("rows = %+v, want only the listed campaign 111", rows)
	}
	if totals.Spend != 40.5 || totals.Impressions != 400 || totals.Clicks != 13 {
		t.Errorf("totals = %+v, want 40.50 / 400 / 13 (the archived campaign 999 included)", totals)
	}
	if totals.Unmeasured != 1 || totals.Conversions != nil || totals.Source != AccountTotalsSourceInsights {
		t.Errorf("totals = %+v, want 1 unmeasured, conversions absent, source %q", totals, AccountTotalsSourceInsights)
	}
}
