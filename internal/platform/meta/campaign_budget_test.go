// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func campaignBudgetInput(adSets int) CampaignInput {
	in := adSetsInput(adSets)
	if adSets == 0 {
		in.GeoTargets = []string{"US"}
	}
	for i := range in.AdSets {
		in.AdSets[i].Budget = 0
	}
	in.Budget, in.CampaignBudget = 50, true
	return in
}

// The campaign carries the budget and the bid strategy, each ad set what the strategy needs and neither
// of the two, and everything else is what a create with ad set budgets sends.
func TestCreateCampaign_CampaignBudget(t *testing.T) {
	bidCap := func(in *CampaignInput) { in.BidCap = 2 }
	costCap := func(in *CampaignInput) { v := 5.0; in.Objective, in.CostCap = "traffic", &v }
	minROAS := func(in *CampaignInput) {
		v := 2.0
		in.Objective, in.PixelID, in.OptimizationGoal, in.MinROAS = "conversions", "123456", "VALUE", &v
	}
	for _, tc := range []struct {
		name     string
		adSets   int
		lifetime bool
		change   func(*CampaignInput)
		strategy string
		onAdSet  map[string]any
	}{
		{name: "one ad set", strategy: "LOWEST_COST_WITHOUT_CAP"},
		{name: "three ad sets", adSets: 3, strategy: "LOWEST_COST_WITHOUT_CAP"},
		{name: "lifetime", adSets: 2, lifetime: true, strategy: "LOWEST_COST_WITHOUT_CAP"},
		{name: "bid cap", adSets: 2, change: bidCap, strategy: "LOWEST_COST_WITH_BID_CAP", onAdSet: map[string]any{"bid_amount": 200.0, "billing_event": "LINK_CLICKS"}},
		{name: "cost cap", adSets: 2, change: costCap, strategy: "COST_CAP", onAdSet: map[string]any{"bid_amount": 500.0}},
		{name: "minimum ROAS", adSets: 2, change: minROAS, strategy: "LOWEST_COST_WITH_MIN_ROAS", onAdSet: map[string]any{"bid_constraints": map[string]any{"roas_average_floor": 20000.0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(in CampaignInput) (*adSetsServer, *CampaignResult) {
				in.LifetimeBudget = tc.lifetime
				if tc.change != nil {
					tc.change(&in)
				}
				s := newAdSetsServer(t, nil)
				r, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), in)
				if err != nil {
					t.Fatal(err)
				}
				return s, r
			}
			held, r := run(campaignBudgetInput(tc.adSets))
			plain := campaignBudgetInput(tc.adSets)
			plain.CampaignBudget = false
			for i := range plain.AdSets {
				plain.Budget, plain.AdSets[i].Budget = 0, 50
			}
			own, ownResult := run(plain)

			field, other := "daily_budget", "lifetime_budget"
			if tc.lifetime {
				field, other = other, field
			}
			campaign, was := held.bodies("campaigns")[0], own.bodies("campaigns")[0]
			if campaign[field] != 5000.0 || campaign["bid_strategy"] != tc.strategy || was["is_adset_budget_sharing_enabled"] != false {
				t.Errorf("campaign = %v, with ad set budgets %v", campaign, was)
			}
			for _, k := range []string{other, "is_adset_budget_sharing_enabled", "bid_amount", "bid_constraints"} {
				if v, sent := campaign[k]; sent {
					t.Errorf("campaign %s = %v", k, v)
				}
			}
			delete(campaign, field)
			delete(campaign, "bid_strategy")
			delete(was, "is_adset_budget_sharing_enabled")
			if !reflect.DeepEqual(campaign, was) {
				t.Errorf("campaign otherwise %v, want %v", campaign, was)
			}

			got, want := held.bodies("adsets"), own.bodies("adsets")
			if len(got) != max(tc.adSets, 1) || len(want) != len(got) {
				t.Fatalf("%d ad sets, %d with ad set budgets", len(got), len(want))
			}
			for i := range got {
				if want[i][field] != 5000.0 || want[i]["bid_strategy"] != tc.strategy {
					t.Errorf("ad set %d with its own budget = %v", i+1, want[i])
				}
				for k, v := range tc.onAdSet {
					if !reflect.DeepEqual(got[i][k], v) {
						t.Errorf("ad set %d %s = %v, want %v", i+1, k, got[i][k], v)
					}
				}
				delete(want[i], field)
				delete(want[i], "bid_strategy")
				if !reflect.DeepEqual(got[i], want[i]) {
					t.Errorf("ad set %d = %v, want %v", i+1, got[i], want[i])
				}
			}
			if !r.CampaignBudget || ownResult.CampaignBudget || !r.BidApplied {
				t.Errorf("result marks: %v, %v", r.CampaignBudget, ownResult.CampaignBudget)
			}
			if steps := strings.Join(r.Steps, "\n"); !strings.Contains(steps, "on the campaign") || strings.Contains(steps, " 0.00") || strings.Contains(steps, "(0.00") {
				t.Errorf("steps = %s", steps)
			}
		})
	}
}

// Call, message and partnership ads keep their destination and partner when the campaign holds the budget.
func TestCreateCampaign_CampaignBudget_OtherAdKinds(t *testing.T) {
	partner := func() CampaignInput {
		in := metaFieldInput()
		in.PartnerPageID = "4242"
		return in
	}
	for name, tc := range map[string]struct {
		in          CampaignInput
		destination any
		partner     any
	}{
		"call":    {callInput(), DestinationPhoneCall, nil},
		"message": {messageInput(MessageAppMessenger), "MESSENGER", nil},
		"partner": {partner(), nil, map[string]any{"sponsor_page_id": "4242"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAdSetsServer(t, nil)
			tc.in.Budget, tc.in.CampaignBudget = 50, true
			r, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), tc.in)
			if err != nil || !r.CampaignBudget {
				t.Fatalf("result %+v, error %v", r, err)
			}
			campaign, adSet, creative := s.bodies("campaigns")[0], s.bodies("adsets")[0], s.bodies("adcreatives")[0]
			field := budgetField(tc.in.LifetimeBudget)
			if campaign[field] != 5000.0 || campaign["bid_strategy"] != "LOWEST_COST_WITHOUT_CAP" {
				t.Errorf("campaign = %v", campaign)
			}
			for _, k := range []string{"daily_budget", "lifetime_budget", "bid_strategy"} {
				if v, sent := adSet[k]; sent {
					t.Errorf("ad set %s = %v", k, v)
				}
			}
			if adSet["destination_type"] != tc.destination || !reflect.DeepEqual(creative["facebook_branded_content"], tc.partner) {
				t.Errorf("ad set %v, creative %v", adSet, creative)
			}
		})
	}
}

// A partial result carries the mark too, so a later budget edit goes to the campaign.
func TestCreateCampaign_CampaignBudget_PartialResult(t *testing.T) {
	for _, n := range []int{0, 2} {
		s := newAdSetsServer(t, map[string]string{"adsets 1": `400 {"error":{"message":"bad","code":100}}`})
		r, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), campaignBudgetInput(n))
		if err == nil || r == nil || !r.CampaignBudget {
			t.Errorf("%d ad sets: result %+v, error %v", n, r, err)
		}
	}
}

func TestCreateCampaign_CampaignBudget_Refusals(t *testing.T) {
	amount := 200.0
	for name, tc := range map[string]struct {
		change func(*CampaignInput)
		want   string
	}{
		"no budget":           {func(in *CampaignInput) { in.Budget = 0 }, "campaignBudget: needs budget"},
		"a budget per ad set": {func(in *CampaignInput) { in.AdSets[1].Budget = 5 }, "metaConfig.adSets entry 2: budget: cannot be combined with campaignBudget"},
		"spend cap":           {func(in *CampaignInput) { in.SpendCap = &amount }, "campaignBudget: cannot be combined with spendCap"},
		"ad schedule":         {func(in *CampaignInput) { in.LifetimeBudget, in.AdSchedule = true, &AdSchedule{} }, "campaignBudget: cannot be combined with adSchedule"},
		"frequency cap":       {func(in *CampaignInput) { in.Objective, in.FrequencyCap = "awareness", &FrequencyCap{} }, "campaignBudget: cannot be combined with frequencyCap"},
		"reuse by name":       {func(in *CampaignInput) { in.AdSets, in.ReconcileByName = nil, true }, "campaignBudget: cannot be combined with a create that may reuse"},
		"cost cap":            {func(in *CampaignInput) { v := 50.0; in.Objective, in.CostCap = "traffic", &v }, "costCap: 50 is not below the budget 50"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAdSetsServer(t, nil)
			in := campaignBudgetInput(2)
			tc.change(&in)
			r, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), in)
			var refusal *domain.PreflightRefusal
			if r != nil || !errors.As(err, &refusal) || !strings.Contains(err.Error(), tc.want) || len(s.sent("")) != 0 {
				t.Errorf("result %v, error %v, requests %v", r, err, s.sent(""))
			}
		})
	}
	// A daily campaign budget under five times the bid cap, and one finer than a cent, need the account's
	// currency, so they are refused after that read and before any write. Neither names an ad set.
	for want, change := range map[string]func(*CampaignInput){
		"at least 5 times the bid":           func(in *CampaignInput) { in.BidCap = 10.01 },
		"finer than the ad account currency": func(in *CampaignInput) { in.Budget = 50.001 },
	} {
		s := newAdSetsServer(t, nil)
		in := campaignBudgetInput(2)
		change(&in)
		_, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), in)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "entry") || len(s.sent("POST")) != 0 {
			t.Errorf("error %v, writes %v", err, s.sent("POST"))
		}
	}
}

func TestCampaignBudget_InvalidIDSendsNothing(t *testing.T) {
	s := newAdSetsServer(t, nil)
	c := biddingClient(s.URL, 100)
	for _, id := range []string{"", "12/34", "12?fields=x"} {
		if _, err := c.GetCampaignBudget(context.Background(), id); !errors.Is(err, ErrInvalidCampaignID) {
			t.Errorf("read %q: %v", id, err)
		}
		if err := c.UpdateCampaignBudget(context.Background(), id, 100, false); !errors.Is(err, ErrInvalidCampaignID) {
			t.Errorf("write %q: %v", id, err)
		}
	}
	if err := c.UpdateCampaignBudget(context.Background(), "555", 0, false); err == nil {
		t.Error("a zero amount was accepted")
	}
	if got := s.sent(""); len(got) != 0 {
		t.Error(fmt.Sprint("requests: ", got))
	}
}
