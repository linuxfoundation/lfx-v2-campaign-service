// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReusedCampaignFrom(t *testing.T) {
	money := func(amount, currency string) *searchMoney {
		return &searchMoney{Amount: amount, CurrencyCode: currency}
	}
	created := func(ms int64) *struct {
		Created struct {
			Time int64 `json:"time"`
		} `json:"created"`
	} {
		s := &struct {
			Created struct {
				Time int64 `json:"time"`
			} `json:"created"`
		}{}
		s.Created.Time = ms
		return s
	}
	for _, tc := range []struct {
		name string
		el   responseElement
		want ReusedCampaign
	}{
		{"lifetime budget, status and creation time",
			responseElement{Status: "PAUSED", TotalBudget: money("500.00", "USD"), ChangeAuditStamps: created(1772442900000)},
			ReusedCampaign{Status: "paused", BudgetAmount: 500, BudgetType: "lifetime", CreatedAt: "2026-03-02T09:15:00Z"}},
		{"daily budget", responseElement{Status: "ACTIVE", DailyBudget: money("120.50", "USD")},
			ReusedCampaign{Status: "active", BudgetAmount: 120.5, BudgetType: "daily"}},
		{"a capped lifetime campaign reports its total", responseElement{TotalBudget: money("900", "USD"), DailyBudget: money("50", "USD")},
			ReusedCampaign{BudgetAmount: 900, BudgetType: "lifetime"}},
		{"another currency is left out", responseElement{Status: "DRAFT", TotalBudget: money("500", "EUR")}, ReusedCampaign{Status: "draft"}},
		{"an unreadable amount is left out", responseElement{TotalBudget: money("lots", "USD")}, ReusedCampaign{}},
		{"a zero amount is left out", responseElement{TotalBudget: money("0", "USD")}, ReusedCampaign{}},
		{"nothing reported", responseElement{}, ReusedCampaign{}},
	} {
		got := reusedCampaignFrom(tc.el)
		if got == nil || *got != tc.want {
			t.Errorf("%s: reusedCampaignFrom = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// reuseServer fakes an ad account whose campaign group "Events | KubeCon | tlf" (100) already
// holds a campaign of the composed name when existing is set, reported with a lifetime budget and
// a creation time, as LinkedIn's campaign search returns them.
func reuseServer(t *testing.T, existing bool) *httptest.Server {
	t.Helper()
	const name = "Events | KubeCon | NA | Traffic | Prospecting | Static | tlf | MoFU"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			switch {
			case strings.HasSuffix(r.URL.Path, "adCampaignGroups/100"):
				_, _ = io.WriteString(w, `{"id":100,"runSchedule":{"start":1}}`)
			case strings.Contains(r.URL.Path, "adCampaignGroups"):
				_, _ = io.WriteString(w, `{"elements":[{"name":"Events | KubeCon | tlf","status":"ACTIVE","id":100}],"metadata":{}}`)
			case strings.Contains(r.URL.Path, "adCampaigns") && existing && strings.Contains(r.URL.RawQuery, "NA"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"elements": []map[string]any{{
						"name": name, "status": "ACTIVE", "id": 777,
						"campaignGroup":          "urn:li:sponsoredCampaignGroup:100",
						"optimizationTargetType": "MAX_CLICK",
						"totalBudget":            map[string]string{"amount": "2500.00", "currencyCode": "USD"},
						"changeAuditStamps":      map[string]any{"created": map[string]int64{"time": 1772442900000}},
					}},
					"metadata": map[string]string{},
				})
			default:
				_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`)
			}
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "adCampaigns"):
			w.Header().Set("x-restli-id", "urn:li:sponsoredCampaign:200")
			_, _ = io.WriteString(w, `{}`)
		case strings.Contains(r.URL.Path, "posts"):
			_, _ = io.WriteString(w, `{"id":"urn:li:share:300"}`)
		case strings.Contains(r.URL.Path, "creatives"):
			_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCreative:400"}`)
		default:
			http.Error(w, "unexpected POST "+r.URL.Path, http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestCreateCampaign_ReportsACampaignReusedByName: a campaign of the composed name already in the
// group is reused, and the result says so in its persisted blob (#722) with what LinkedIn reported
// about it, rather than reading as created. A campaign this run creates reports neither.
func TestCreateCampaign_ReportsACampaignReusedByName(t *testing.T) {
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(reuseServer(t, true).URL), WithClock(fixedClock()))
	res, err := c.CreateCampaign(context.Background(), validCampaignInput())
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if res.CampaignID != "777" || !res.CampaignReused || res.CampaignCreated || res.BidApplied {
		t.Fatalf("result = id %s, reused %v, created %v, bid applied %v; want the reused 777", res.CampaignID, res.CampaignReused, res.CampaignCreated, res.BidApplied)
	}
	want := ReusedCampaign{Status: "active", BudgetAmount: 2500, BudgetType: "lifetime", CreatedAt: "2026-03-02T09:15:00Z"}
	if res.ReusedCampaign == nil || *res.ReusedCampaign != want {
		t.Errorf("reused campaign = %+v, want %+v", res.ReusedCampaign, want)
	}
	blob, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(blob), `"campaignReused":true`) || !strings.Contains(string(blob), `"reusedCampaign":{"status":"active","budgetAmount":2500,"budgetType":"lifetime","createdAt":"2026-03-02T09:15:00Z"}`) {
		t.Errorf("result blob %s does not record the reuse", blob)
	}

	fresh := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(reuseServer(t, false).URL), WithClock(fixedClock()))
	res, err = fresh.CreateCampaign(context.Background(), validCampaignInput())
	if err != nil {
		t.Fatalf("CreateCampaign (fresh): %v", err)
	}
	if res.CampaignID != "200" || res.CampaignReused || res.ReusedCampaign != nil || !res.CampaignCreated {
		t.Errorf("fresh result = id %s, reused %v %+v, created %v; want a created 200", res.CampaignID, res.CampaignReused, res.ReusedCampaign, res.CampaignCreated)
	}
	if blob, _ := json.Marshal(res); strings.Contains(string(blob), "campaignReused") || strings.Contains(string(blob), "reusedCampaign") {
		t.Errorf("fresh result blob %s mentions a reuse", blob)
	}
}
