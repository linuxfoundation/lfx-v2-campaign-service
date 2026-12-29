// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func roasOf(v float64) *float64 { return &v }

func valueInput() CampaignInput {
	in := metaFieldInput()
	in.Objective, in.PixelID, in.OptimizationGoal = "conversions", "4242", "VALUE"
	return in
}

// TestCreateCampaign_ValueBidding: VALUE changes the goal and nothing else; a minimum ROAS adds the
// strategy and the scaled floor, and never a bid_amount.
func TestCreateCampaign_ValueBidding(t *testing.T) {
	adSet := func(t *testing.T, in CampaignInput) map[string]any {
		t.Helper()
		es := newEstimateServer(t, http.StatusOK, readyEstimate)
		if _, err := biddingClient(es.URL, 100).CreateCampaign(context.Background(), in); err != nil {
			t.Fatalf("CreateCampaign: %v", err)
		}
		return es.sent().adSet
	}
	plain := valueInput()
	plain.OptimizationGoal = ""
	want := adSet(t, plain)
	if want["optimization_goal"] != "OFFSITE_CONVERSIONS" {
		t.Fatalf("conversions goal = %v", want["optimization_goal"])
	}
	named := valueInput()
	named.OptimizationGoal = "offsite_conversions"
	if got := adSet(t, named); !reflect.DeepEqual(got, want) {
		t.Fatalf("the objective's own goal changed the ad set: %v\nwant %v", got, want)
	}

	want["optimization_goal"] = "VALUE"
	value := valueInput()
	value.OptimizationGoal, value.ConversionEvent = " value ", "purchase"
	if got := adSet(t, value); !reflect.DeepEqual(got, want) {
		t.Fatalf("ad set = %v\nwant %v", got, want)
	}

	want["bid_strategy"] = "LOWEST_COST_WITH_MIN_ROAS"
	for minROAS, floor := range map[float64]float64{0.01: 100, 1.1: 11000, 2.0001: 20001, 0.0123: 123, 1000: 10000000} {
		in := valueInput()
		in.MinROAS = roasOf(minROAS)
		want["bid_constraints"] = map[string]any{"roas_average_floor": floor}
		got := adSet(t, in)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("minRoas %v: ad set = %v\nwant %v", minROAS, got, want)
		}
		bid := AdSetBid{BidStrategy: "LOWEST_COST_WITH_MIN_ROAS", BillingEvent: "IMPRESSIONS", OptimizationGoal: "VALUE"}
		if bid.CPCBidCap() {
			t.Fatal("a minimum ROAS must not read as a link-click bid cap")
		}
	}
}

// TestValueBiddingRefusalsSendNothing: each combination Meta does not take is refused before any request,
// by the create and, for what the estimate reads, by the estimate.
func TestValueBiddingRefusalsSendNothing(t *testing.T) {
	cost := 5.0
	for name, tc := range map[string]struct {
		edit     func(*CampaignInput)
		want     string
		estimate bool
	}{
		"traffic": {func(in *CampaignInput) { in.Objective, in.PixelID = "traffic", "" }, "metaConfig.optimizationGoal: \"VALUE\" is not one of", true},
		"custom conversion": {func(in *CampaignInput) {
			in.PixelID, in.CustomConversionID = "", "7788"
		}, "cannot be used with customConversionId", true},
		"another event":  {func(in *CampaignInput) { in.ConversionEvent = "LEAD" }, "needs the PURCHASE conversion event", true},
		"cost cap":       {func(in *CampaignInput) { in.CostCap = &cost }, "metaConfig.costCap: cannot be combined with optimizationGoal VALUE", false},
		"floor, no goal": {func(in *CampaignInput) { in.OptimizationGoal, in.MinROAS = "", roasOf(2) }, "metaConfig.minRoas: needs optimizationGoal VALUE", false},
		"zero":           {func(in *CampaignInput) { in.MinROAS = roasOf(0) }, "from 0.01 to 1000", false},
		"below":          {func(in *CampaignInput) { in.MinROAS = roasOf(0.0099) }, "from 0.01 to 1000", false},
		"above":          {func(in *CampaignInput) { in.MinROAS = roasOf(1000.0001) }, "from 0.01 to 1000", false},
		"not a number":   {func(in *CampaignInput) { in.MinROAS = roasOf(math.NaN()) }, "from 0.01 to 1000", false},
		"too fine":       {func(in *CampaignInput) { in.MinROAS = roasOf(1.23456) }, "more than four decimal places", false},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				t.Errorf("no request may be sent, got %s %s", r.Method, r.URL)
			}))
			defer srv.Close()
			in := valueInput()
			tc.edit(&in)
			if res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in); res != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCampaign = %+v, %v; want %q", res, err, tc.want)
			}
			if tc.estimate {
				if _, err := PrepareAudienceEstimate(in, "987654321"); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("PrepareAudienceEstimate = %v; want %q", err, tc.want)
				}
			}
		})
	}
}
