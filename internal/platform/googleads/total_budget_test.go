// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// G16: a campaign total budget (period CUSTOM_PERIOD, total_amount_micros) at create.

func TestValidateTotalBudget(t *testing.T) {
	for _, tc := range []struct {
		name       string
		kind       string
		lifetime   bool
		start, end string
		want       string // the refusal; "" accepts
	}{
		{"daily is never checked", campaignKindDisplay, false, "", "", ""},
		{"search, 3 days", campaignKindSearch, true, "2027-01-01", "2027-01-03", ""},
		{"search, 90 days", campaignKindSearch, true, "2027-01-01", "2027-03-31", ""},
		{"performance max", campaignKindPerformanceMax, true, "2027-01-01", "2027-01-31", ""},
		{"demand gen, a year", campaignKindDemandGen, true, "2027-01-01", "2027-12-31", ""},
		{"search, 91 days", campaignKindSearch, true, "2027-01-01", "2027-04-01", "flight of 3 to 90 days"},
		{"demand gen, over a year", campaignKindDemandGen, true, "2027-01-01", "2028-01-01", "flight of 3 to 365 days"},
		{"2 days", campaignKindSearch, true, "2027-01-01", "2027-01-02", "is 2"},
		{"no end date", campaignKindSearch, true, "2027-01-01", "", "needs both startDate and endDate"},
		{"no start date", campaignKindSearch, true, "", "2027-01-10", "needs both startDate and endDate"},
		{"display", campaignKindDisplay, true, "2027-01-01", "2027-01-10", "not supported on"},
		{"video", campaignKindVideo, true, "2027-01-01", "2027-01-10", "not supported on"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTotalBudget(tc.kind, tc.lifetime, tc.start, tc.end)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// A total budget reaches campaignBudgets:mutate as CUSTOM_PERIOD + totalAmountMicros with no
// daily amountMicros, still non-shared, and the step names it as a total.
func TestCreateCampaign_TotalBudgetOnTheBudget(t *testing.T) {
	budgetH, readBudget := capturedMutate(1, func(int) string { return "customers/1234567890/campaignBudgets/111" })
	c := newCampaignClient(t, budgetH, okCampaign)
	res, err := c.CreateCampaign(context.Background(), totalBudgetInput(sampleInput()))
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	assertTotalBudgetWire(t, readBudget())
	if !containsStep(res.Steps, "500.00 total for the flight") {
		t.Errorf("steps = %v, want the total budget line", res.Steps)
	}
}

// Left false, the budget body carries neither period nor totalAmountMicros: the daily body sent
// before G16.
func TestCreateCampaign_DailyBudgetUnchanged(t *testing.T) {
	budgetH, readBudget := capturedMutate(1, func(int) string { return "customers/1234567890/campaignBudgets/111" })
	c := newCampaignClient(t, budgetH, okCampaign)
	res, err := c.CreateCampaign(context.Background(), sampleInput())
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	body := readBudget()
	for _, k := range []string{`"period"`, `"totalAmountMicros"`} {
		if strings.Contains(body, k) {
			t.Errorf("budget create = %s, want no %s on a daily budget", body, k)
		}
	}
	if !containsStep(res.Steps, "50.00/day in account currency") {
		t.Errorf("steps = %v, want the daily budget line", res.Steps)
	}
}

// The shared preflight accepts a Demand Gen total budget and refuses one without an end date.
func TestValidateCampaignInputKind_TotalBudgetNeedsAnEndDate(t *testing.T) {
	c := NewClient(testCreds(), testAccount())
	in := demandGenInput()
	in.LifetimeBudget = true
	in.StartDate, in.EndDate = "2027-01-01", "2027-01-10"
	if err := c.ValidateCampaignInputKind(CampaignKindDemandGen, in); err != nil {
		t.Fatalf("Demand Gen: err = %v, want nil", err)
	}
	in.EndDate = ""
	err := c.ValidateCampaignInputKind(CampaignKindDemandGen, in)
	if err == nil || !strings.Contains(err.Error(), "needs both startDate and endDate") {
		t.Fatalf("err = %v, want the end date refusal", err)
	}
}

// totalBudgetWire is what every total-budget channel's campaignBudgets:mutate must carry.
func assertTotalBudgetWire(t *testing.T, body string) {
	t.Helper()
	for _, want := range []string{`"period":"CUSTOM_PERIOD"`, `"totalAmountMicros":500000000`, `"explicitlyShared":false`} {
		if !strings.Contains(body, want) {
			t.Errorf("budget create = %s, want %s", body, want)
		}
	}
	if strings.Contains(body, `"amountMicros"`) {
		t.Errorf("budget create = %s, want no daily amountMicros", body)
	}
}

func totalBudgetInput(in CampaignInput) CampaignInput {
	in.Budget = 500
	in.LifetimeBudget = true
	in.StartDate, in.EndDate = "2027-01-01", "2027-01-31"
	return in
}

// The Performance Max and Demand Gen cascades send their budget through withTotal too.
func TestCreatePerformanceMaxCampaign_TotalBudgetOnTheBudget(t *testing.T) {
	budgetH, readBudget := capturedMutate(1, func(int) string { return "customers/1234567890/campaignBudgets/111" })
	assetH, _ := okPMaxAssets()
	groupH, _ := okPMaxGroup()
	cascade := pmaxCascade(t, pmaxImages(t), assetH, groupH)
	srv := demandGenTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "campaignBudgets:mutate") {
			budgetH(w, r)
			return
		}
		cascade(w, r)
	})
	c := demandGenClient(t, srv)
	in := totalBudgetInput(demandGenInput())
	in.PerformanceMaxCreative = pmaxCreativeAt(srv.URL)
	if _, err := c.CreatePerformanceMaxCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreatePerformanceMaxCampaign: %v", err)
	}
	assertTotalBudgetWire(t, readBudget())
}

func TestCreateDemandGenCampaign_TotalBudgetOnTheBudget(t *testing.T) {
	budgetH, readBudget := capturedMutate(1, func(int) string { return "customers/1234567890/campaignBudgets/111" })
	assetH, _ := okCreativeAssets()
	adH, _ := capturedMutate(1, func(int) string { return "customers/1234567890/adGroupAds/333~444" })
	cascade := demandGenCascade(t, twoImages(t), assetH, adH)
	srv := demandGenTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "campaignBudgets:mutate") {
			budgetH(w, r)
			return
		}
		cascade(w, r)
	})
	c := demandGenClient(t, srv)
	if _, err := c.CreateDemandGenCampaign(context.Background(), totalBudgetInput(creativeInput(creativeAt(srv.URL)))); err != nil {
		t.Fatalf("CreateDemandGenCampaign: %v", err)
	}
	assertTotalBudgetWire(t, readBudget())
}

// A total-budget create that meets DUPLICATE_NAME never adopts the existing budget: the reuse
// path adopts only a DAILY budget and would set the whole-flight total as its daily amount.
func TestCreateCampaign_TotalBudgetNeverReusesABudget(t *testing.T) {
	var campaigns atomic.Int32
	c := newCampaignClient(t,
		gaqlError(http.StatusBadRequest, "campaignBudgetError", "DUPLICATE_NAME"),
		func(w http.ResponseWriter, r *http.Request) { campaigns.Add(1); okCampaign(w, r) },
	)
	_, err := c.CreateCampaign(context.Background(), totalBudgetInput(sampleInput()))
	if err == nil || !strings.Contains(err.Error(), "never reuses an existing budget") {
		t.Fatalf("err = %v, want the total-budget reuse refusal", err)
	}
	if n := campaigns.Load(); n != 0 {
		t.Errorf("campaigns:mutate sent %d times, want none", n)
	}
}

// A total-budget create whose 2xx names no budget is refused before any lookup: the
// unreadable-2xx recovery accepts a DAILY budget at the amount passed in, which here is the
// whole-flight total.
func TestCreateCampaign_TotalBudgetUnreadableCreateNeverRecovers(t *testing.T) {
	var searches, campaigns atomic.Int32
	c := newCampaignClientSearch(t,
		func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"results":[{}]}`) },
		func(w http.ResponseWriter, r *http.Request) { campaigns.Add(1); okCampaign(w, r) },
		okAdGroup, okAdGroupAd,
		func(w http.ResponseWriter, r *http.Request) { searches.Add(1); emptySearchPage(w, r) },
	)
	_, err := c.CreateCampaign(context.Background(), totalBudgetInput(sampleInput()))
	if err == nil || !strings.Contains(err.Error(), "a total budget is never recovered by lookup") {
		t.Fatalf("err = %v, want the total-budget recovery refusal", err)
	}
	if n := searches.Load(); n != 0 {
		t.Errorf("googleAds:search sent %d times, want none", n)
	}
	if n := campaigns.Load(); n != 0 {
		t.Errorf("campaigns:mutate sent %d times, want none", n)
	}
}

// The account monitor reads a total budget's whole-flight amount (G16): Google sends
// totalAmountMicros and no amountMicros, which used to read as a trusted $0 daily budget.
func TestListAccountCampaigns_ReadsTotalBudget(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(tokenHandler))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{
			"campaign":{"id":"222","name":"Campaign Two","status":"ENABLED","advertisingChannelType":"SEARCH"},
			"campaignBudget":{"totalAmountMicros":"500000000"},
			"metrics":{"impressions":"100","clicks":"5","costMicros":"2500000"}
		}]}`)
	}))
	t.Cleanup(apiSrv.Close)
	c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL))
	rows, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	if len(rows) != 1 || rows[0].BudgetTotalUSD != 500 || rows[0].BudgetDailyUSD != 0 || rows[0].FetchFailed {
		t.Fatalf("rows = %+v, want one row with BudgetTotalUSD 500, BudgetDailyUSD 0, not FetchFailed", rows)
	}
}
