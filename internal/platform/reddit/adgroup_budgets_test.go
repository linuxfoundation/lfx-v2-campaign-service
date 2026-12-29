// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// A split create with per-ad-group budgets (#902) turns CBO off on the campaign, sends no campaign
// budget or bidding, and gives each ad group its own goal_type and goal_value by its role.
func TestCreateCampaign_AdGroupBudgetsSplitPayload(t *testing.T) {
	a := &variantAPI{}
	in := splitInput()
	in.BudgetUSD = 500
	in.BudgetType = BudgetTypeDaily
	in.AdGroupBudgets = &AdGroupBudgets{Communities: 300, Keywords: 200}
	res, err := a.client(t).CreateCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	a.lock(t)
	if len(a.campaigns) != 1 || len(a.adGroups) != 2 {
		t.Fatalf("campaign POSTs %d, ad group POSTs %d, want 1 and 2", len(a.campaigns), len(a.adGroups))
	}
	campaign := a.campaigns[0]
	if campaign["is_campaign_budget_optimization"] != false {
		t.Errorf("is_campaign_budget_optimization = %v, want false", campaign["is_campaign_budget_optimization"])
	}
	for _, k := range []string{"goal_type", "goal_value", "bid_strategy", "bid_type", "start_time", "end_time", "optimization_goal", "conversion_pixel_id", "view_through_conversion_type", "spend_cap"} {
		if v, has := campaign[k]; has {
			t.Errorf("campaign sent %s = %v; CBO off keeps it off the campaign", k, v)
		}
	}
	for i, want := range []float64{300_000_000, 200_000_000} {
		g := a.adGroups[i]
		if g["goal_type"] != GoalTypeDailySpend || g["goal_value"] != want || g["bid_strategy"] != "BIDLESS" {
			t.Errorf("ad group %d: goal_type=%v goal_value=%v bid_strategy=%v, want DAILY_SPEND %v BIDLESS", i+1, g["goal_type"], g["goal_value"], g["bid_strategy"], want)
		}
		// #1173: what the campaign no longer carries, each ad group does.
		for _, k := range []string{"start_time", "end_time", "optimization_goal", "bid_type", "conversion_pixel_id"} {
			if v, _ := g[k].(string); v == "" {
				t.Errorf("ad group %d sent no %s", i+1, k)
			}
		}
	}
	if !strings.Contains(strings.Join(res.Steps, "\n"), "campaign budget optimization off: communities ad group $300, keywords ad group $200") {
		t.Errorf("steps do not name the ad-group budgets: %v", res.Steps)
	}
}

// One ad group takes adGroup; a manual CPC bid stays on the ad group, and the campaign carries
// no strategy, which the bid lever reads as "the ad group governs".
func TestCreateCampaign_AdGroupBudgetsSingleWithManualBid(t *testing.T) {
	s := &redditBiddingServer{}
	in := redditBiddingInput("traffic", 0.75)
	in.AdGroupBudgets = &AdGroupBudgets{AdGroup: 500}
	if _, err := s.client(t).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	campaign, adGroup, _ := s.snapshot()
	if _, has := campaign["bid_strategy"]; has || campaign["is_campaign_budget_optimization"] != false {
		t.Errorf("campaign = %v, want CBO off and no bid_strategy", campaign)
	}
	if adGroup["goal_type"] != GoalTypeLifetimeSpend || adGroup["goal_value"] != float64(500_000_000) ||
		adGroup["bid_strategy"] != BidStrategyManual || adGroup["bid_value"] != float64(750_000) {
		t.Errorf("ad group = %v, want LIFETIME_SPEND 500000000, MANUAL_BIDDING 750000", adGroup)
	}
}

// With CBO off the objective's attribution window goes on the ad group (#1173).
func TestCreateCampaign_AdGroupBudgetsAttributionWindow(t *testing.T) {
	s := &redditBiddingServer{}
	in := redditBiddingInput("conversions", 0)
	in.AdGroupBudgets = &AdGroupBudgets{AdGroup: 500}
	if _, err := s.client(t).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	campaign, adGroup, _ := s.snapshot()
	if v, has := campaign["view_through_conversion_type"]; has {
		t.Errorf("campaign sent view_through_conversion_type = %v", v)
	}
	if adGroup["view_through_conversion_type"] != "SEVEN_DAY_CLICKS_ONE_DAY_VIEW" {
		t.Errorf("ad group view_through_conversion_type = %v, want SEVEN_DAY_CLICKS_ONE_DAY_VIEW", adGroup["view_through_conversion_type"])
	}
}

// A spend cap is the campaign's spend_cap in micro-units: with CBO on under a daily budget (#1176),
// with CBO off under either.
func TestCreateCampaign_SpendCap(t *testing.T) {
	for _, cboOff := range []bool{false, true} {
		s := &redditBiddingServer{}
		in := redditBiddingInput("conversions", 0)
		in.SpendCap = 750.5
		if cboOff {
			in.AdGroupBudgets = &AdGroupBudgets{AdGroup: 500}
		} else {
			in.BudgetType = BudgetTypeDaily
		}
		if _, err := s.client(t).CreateCampaign(context.Background(), in); err != nil {
			t.Fatalf("CreateCampaign (cbo off %t): %v", cboOff, err)
		}
		campaign, adGroup, _ := s.snapshot()
		if campaign["spend_cap"] != float64(750_500_000) {
			t.Errorf("cbo off %t: spend_cap = %v, want 750500000", cboOff, campaign["spend_cap"])
		}
		if _, has := adGroup["spend_cap"]; has {
			t.Errorf("cbo off %t: the ad group sent spend_cap", cboOff)
		}
	}
}

// Every refusal is a preflight refusal raised before any mutating request.
func TestCreateCampaign_AdGroupBudgetsRefusalsSendNoMutation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*CampaignInput)
		want   string
	}{
		{"attribution window", func(in *CampaignInput) {
			in.AttributionWindow = "SEVEN_DAY_CLICKS"
			in.AdGroupBudgets = &AdGroupBudgets{AdGroup: 500}
		}, "attributionWindow needs campaign budget optimization"},
		{"schedule", func(in *CampaignInput) {
			one, nine, five := 1, 9, 17
			in.Schedule = []ScheduleWindow{{StartDay: &one, StartHour: &nine, EndDay: &one, EndHour: &five}}
			in.AdGroupBudgets = &AdGroupBudgets{AdGroup: 500}
		}, "schedule (dayparting)"},
		{"bid strategy", func(in *CampaignInput) {
			in.BidStrategy, in.BidValue = BidStrategyTargetCost, 2
			in.AdGroupBudgets = &AdGroupBudgets{AdGroup: 500}
		}, "target cost or cost cap"},
		{"split keys on one ad group", func(in *CampaignInput) {
			in.AdGroupBudgets = &AdGroupBudgets{Communities: 250, Keywords: 250}
		}, `set "adGroup" instead`},
		{"total differs from budgetUsd", func(in *CampaignInput) {
			in.AdGroupBudgets = &AdGroupBudgets{AdGroup: 400}
		}, "must equal the total of adGroupBudgets, 400"},
		{"zero ad-group budget", func(in *CampaignInput) {
			in.AdGroupBudgets = &AdGroupBudgets{}
		}, "adGroupBudgets.adGroup must be a finite number greater than zero"},
		// The campaign total ($9 a day) clears the floor; the keywords ad group ($4) does not.
		{"an ad group under the daily floor", func(in *CampaignInput) {
			in.Subreddits, in.Keywords = []string{"linux"}, []string{"k8s"}
			in.BudgetUSD = 9
			in.BudgetType = BudgetTypeDaily
			in.AdGroupBudgets = &AdGroupBudgets{Communities: 5, Keywords: 4}
		}, "adGroupBudgets.keywords: daily budget $4.00 is below"},
		{"sub-micro spend cap", func(in *CampaignInput) { in.SpendCap = 1.0000001 }, "spendCap 1.0000001 is not a whole number"},
		{"spend cap on a lifetime campaign budget", func(in *CampaignInput) { in.SpendCap = 750 }, `spendCap needs budgetType "daily" or adGroupBudgets`},
		{"negative spend cap", func(in *CampaignInput) { in.SpendCap = -1 }, "spendCap must be a finite number greater than zero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &redditBiddingServer{}
			in := redditBiddingInput("conversions", 0)
			tc.mutate(&in)
			res, err := s.client(t).CreateCampaign(context.Background(), in)
			var refusal *domain.PreflightRefusal
			if err == nil || !errors.As(err, &refusal) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a preflight refusal naming %q", err, tc.want)
			}
			if _, _, posts := s.snapshot(); res != nil || posts != 0 {
				t.Fatalf("result=%+v posts=%d, want nil and 0", res, posts)
			}
		})
	}
}

func TestResolveAdGroupBudgets(t *testing.T) {
	for _, tc := range []struct {
		name   string
		b      AdGroupBudgets
		split  bool
		budget float64
		want   string
	}{
		{"split ok", AdGroupBudgets{Communities: 0.5, Keywords: 0.25}, true, 0.75, ""},
		{"single ok", AdGroupBudgets{AdGroup: 10}, false, 10, ""},
		{"split missing keywords", AdGroupBudgets{Communities: 10}, true, 10, "adGroupBudgets.keywords must be"},
		{"split with adGroup", AdGroupBudgets{AdGroup: 10, Communities: 5, Keywords: 5}, true, 20, "makes two"},
		{"single with keywords", AdGroupBudgets{Keywords: 10}, false, 10, "makes one"},
		{"over the ceiling", AdGroupBudgets{AdGroup: redditMaxBudgetUSD + 1}, false, redditMaxBudgetUSD + 1, "at most"},
		{"rounds to zero", AdGroupBudgets{AdGroup: 0.0000001}, false, 0.0000001, "rounds to zero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ResolveAdGroupBudgets(tc.b, tc.split, tc.budget)
			if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestValidateAdGroupBudgetFloors(t *testing.T) {
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 10)
	// $50 over 10 days clears $5 a day; $40 does not, and the refusal names the ad group.
	if err := ValidateAdGroupBudgetFloors(AdGroupBudgets{Communities: 50, Keywords: 50}, GoalTypeLifetimeSpend, start, end); err != nil {
		t.Fatalf("err = %v", err)
	}
	err := ValidateAdGroupBudgetFloors(AdGroupBudgets{Communities: 60, Keywords: 40}, GoalTypeLifetimeSpend, start, end)
	if err == nil || !strings.HasPrefix(err.Error(), "adGroupBudgets.keywords: lifetime budget $40.00") {
		t.Fatalf("err = %v, want the keywords ad group's floor", err)
	}
}

func TestSplitsAdGroups(t *testing.T) {
	if !SplitsAdGroups([]string{"r/linux"}, []string{"k8s"}) || SplitsAdGroups([]string{" "}, []string{"k8s"}) || SplitsAdGroups([]string{"linux"}, nil) {
		t.Fatal("SplitsAdGroups disagrees with the create's split rule")
	}
}
