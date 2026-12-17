// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"strings"
	"testing"
)

// #820: the monitor's analytics read projects oneClickLeads and oneClickLeadFormOpens and carries
// them onto the row. A campaign whose element omits them (or reports a negative), and a campaign
// LinkedIn left out of the pivot, stay nil — not read, never zero.
func TestListAccountCampaigns_LeadsAndFormOpens(t *testing.T) {
	srv, rec := adAccountsServer(t,
		`{"elements":[`+
			`{"id":111,"name":"C111","status":"ACTIVE"},`+
			`{"id":222,"name":"C222","status":"ACTIVE"},`+
			`{"id":333,"name":"C333","status":"ACTIVE"},`+
			`{"id":444,"name":"C444","status":"PAUSED"}],"metadata":{}}`,
		`{"elements":[`+
			`{"pivotValues":["urn:li:sponsoredCampaign:111"],"impressions":1000,"clicks":50,"costInLocalCurrency":"40.00","oneClickLeads":7,"oneClickLeadFormOpens":21},`+
			`{"pivotValues":["urn:li:sponsoredCampaign:222"],"impressions":800,"clicks":20,"costInLocalCurrency":"10.00"},`+
			`{"pivotValues":["urn:li:sponsoredCampaign:333"],"impressions":900,"clicks":30,"costInLocalCurrency":"12.00","oneClickLeads":-1,"oneClickLeadFormOpens":0}]}`,
	)
	c := NewClient(Credentials{AccessToken: "tok-secret-abc"}, RuntimeConfig{}, WithBaseURL(srv.URL))
	rows, err := c.ListAccountCampaigns(context.Background(), "512345678", 7)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	byID := map[string]AccountCampaignRow{}
	for _, r := range rows {
		byID[r.CampaignID] = r
	}
	if r := byID["111"]; r.Leads == nil || *r.Leads != 7 || r.LeadFormOpens == nil || *r.LeadFormOpens != 21 {
		t.Errorf("111 leads = %v / %v, want 7 / 21", r.Leads, r.LeadFormOpens)
	}
	if r := byID["222"]; r.Leads != nil || r.LeadFormOpens != nil {
		t.Errorf("222 omitted the metrics but reads %v / %v, want nil / nil", r.Leads, r.LeadFormOpens)
	}
	if r := byID["333"]; r.Leads != nil || r.LeadFormOpens == nil || *r.LeadFormOpens != 0 {
		t.Errorf("333 leads = %v / %v, want nil (negative) / a measured 0", r.Leads, r.LeadFormOpens)
	}
	if r := byID["444"]; r.Leads != nil || r.LeadFormOpens != nil {
		t.Errorf("444 had no activity but reads %v / %v, want nil / nil", r.Leads, r.LeadFormOpens)
	}
	for _, u := range rec.all() {
		if strings.Contains(u, "/adAnalytics") && !strings.Contains(u, "oneClickLeads,oneClickLeadFormOpens") {
			t.Errorf("analytics request = %s, want oneClickLeads and oneClickLeadFormOpens projected", u)
		}
	}
}
