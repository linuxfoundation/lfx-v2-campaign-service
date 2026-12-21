// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"net/http"
	"strings"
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
	var budgetBody map[string]any
	c := newCampaignClient(t,
		func(w http.ResponseWriter, r *http.Request) { budgetBody = decode(t, r); okBudget(w, r) },
		okCampaign,
	)
	in := sampleInput()
	in.Budget = 500
	in.LifetimeBudget = true
	in.StartDate, in.EndDate = "2027-01-01", "2027-01-31"
	res, err := c.CreateCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	op := firstCreate(t, budgetBody)
	if op["period"] != "CUSTOM_PERIOD" {
		t.Errorf("period = %v, want CUSTOM_PERIOD", op["period"])
	}
	if op["totalAmountMicros"] != float64(500*microsPerUnit) {
		t.Errorf("totalAmountMicros = %v, want %d", op["totalAmountMicros"], 500*microsPerUnit)
	}
	if _, ok := op["amountMicros"]; ok {
		t.Errorf("amountMicros = %v, want it absent on a total budget", op["amountMicros"])
	}
	if op["explicitlyShared"] != false {
		t.Errorf("explicitlyShared = %v, want false", op["explicitlyShared"])
	}
	if !containsStep(res.Steps, "500.00 total for the flight") {
		t.Errorf("steps = %v, want the total budget line", res.Steps)
	}
}

// Left false, the budget body carries neither period nor totalAmountMicros: the daily body sent
// before G16.
func TestCreateCampaign_DailyBudgetUnchanged(t *testing.T) {
	var budgetBody map[string]any
	c := newCampaignClient(t,
		func(w http.ResponseWriter, r *http.Request) { budgetBody = decode(t, r); okBudget(w, r) },
		okCampaign,
	)
	res, err := c.CreateCampaign(context.Background(), sampleInput())
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	op := firstCreate(t, budgetBody)
	for _, k := range []string{"period", "totalAmountMicros"} {
		if _, ok := op[k]; ok {
			t.Errorf("%s = %v, want it absent on a daily budget", k, op[k])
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
