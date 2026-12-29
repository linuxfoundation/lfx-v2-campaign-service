// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func TestCreateBidType(t *testing.T) {
	for _, tc := range []struct {
		objective, goal string
		cpv15           bool
		want            string
	}{
		{"traffic", "CLICKS", true, BidTypeCPC},
		{"traffic", "LANDING_PAGE_VISIT", false, BidTypeCPM}, // #1175
		{"awareness", "", true, BidTypeCPM},
		{"conversions", "PURCHASE", true, BidTypeCPM},
		{"video_views", "VIDEO_VIEW_6S", true, BidTypeCPM},
		{"video_views", "VIDEO_VIEW_15S", false, BidTypeCPM},  // unchanged until the deployment opts in
		{"video_views", "VIDEO_VIEW_15S", true, BidTypeCPV15}, // #882
	} {
		if got := createBidType(tc.objective, tc.goal, tc.cpv15); got != tc.want {
			t.Errorf("createBidType(%q, %q, %v) = %q, want %q", tc.objective, tc.goal, tc.cpv15, got, tc.want)
		}
	}
}

func TestManualBidSupported(t *testing.T) {
	for _, tc := range []struct {
		objective, goal string
		cboOff          bool
		want            string
		ok              bool
	}{
		{"traffic", "", false, "", false}, // #881
		{"traffic", "", true, BidTypeCPC, true},
		{"awareness", "", false, "", false}, // MANUAL_BIDDING is not a campaign strategy
		{"awareness", "", true, BidTypeCPM, true},
		{"video_views", "video_view_15s", true, BidTypeCPV15, true},
		{"video_views", "VIDEO_VIEW_15S", false, "", false},
		{"video_views", "VIDEO_VIEW_6S", true, "", false},
		{"conversions", "", true, "", false},
		{"", "", true, "", false}, // the default objective, conversions
	} {
		got, ok := ManualBidSupported(tc.objective, tc.goal, tc.cboOff)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ManualBidSupported(%q, %q, %v) = %q, %v; want %q, %v", tc.objective, tc.goal, tc.cboOff, got, ok, tc.want, tc.ok)
		}
	}
}

func TestCheckManualBidRange(t *testing.T) {
	for _, tc := range []struct {
		bidType string
		amount  float64
		ok      bool
	}{
		{BidTypeCPM, 3.49, false}, {BidTypeCPM, 3.5, true}, {BidTypeCPM, 100, true}, {BidTypeCPM, 100.01, false},
		{BidTypeCPC, 0.5, true}, {BidTypeCPV15, 0.02, true},
	} {
		if err := CheckManualBidRange(tc.bidType, tc.amount); (err == nil) != tc.ok {
			t.Errorf("CheckManualBidRange(%s, %v) = %v, want ok=%v", tc.bidType, tc.amount, err, tc.ok)
		}
	}
}

// With VideoCPV15, a 15-second video goal bids CPV15 on the campaign and the ad group, automatic
// bidding included; without it the payload is unchanged (CPM).
func TestCreateCampaign_VideoView15SBidsCPV15(t *testing.T) {
	for _, tc := range []struct {
		cpv15 bool
		want  string
	}{{false, BidTypeCPM}, {true, BidTypeCPV15}} {
		s := &redditBiddingServer{}
		in := redditBiddingInput("video_views", 0)
		in.VideoGoal = "VIDEO_VIEW_15S"
		in.VideoCPV15 = tc.cpv15
		if _, err := s.client(t).CreateCampaign(context.Background(), in); err != nil {
			t.Fatalf("CreateCampaign: %v", err)
		}
		campaign, adGroup, _ := s.snapshot()
		if campaign["bid_type"] != tc.want || adGroup["bid_type"] != tc.want {
			t.Fatalf("VideoCPV15=%v: bid_type campaign=%v ad group=%v, want %s on both", tc.cpv15, campaign["bid_type"], adGroup["bid_type"], tc.want)
		}
	}
}

// With per-ad-group budgets, awareness takes a manual CPM bid and a 15-second video goal a manual
// CPV15 bid: the ad group carries MANUAL_BIDDING, the bid type and bid_value; the campaign none.
func TestCreateCampaign_ManualCPMAndCPV15WithAdGroupBudgets(t *testing.T) {
	for _, tc := range []struct {
		objective, goal, bidType string
		bid                      float64
		micros                   float64
	}{
		{"awareness", "", BidTypeCPM, 5.25, 5_250_000},
		{"video_views", "VIDEO_VIEW_15S", BidTypeCPV15, 0.04, 40_000},
	} {
		t.Run(tc.objective, func(t *testing.T) {
			s := &redditBiddingServer{}
			in := redditBiddingInput(tc.objective, tc.bid)
			in.VideoGoal = tc.goal
			in.AdGroupBudgets = &AdGroupBudgets{AdGroup: 500}
			if _, err := s.client(t).CreateCampaign(context.Background(), in); err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			campaign, adGroup, _ := s.snapshot()
			if _, has := campaign["bid_strategy"]; has {
				t.Errorf("campaign sent bid_strategy %v; CBO off keeps bidding on the ad group", campaign["bid_strategy"])
			}
			if adGroup["bid_strategy"] != BidStrategyManual || adGroup["bid_type"] != tc.bidType || adGroup["bid_value"] != tc.micros {
				t.Errorf("ad group bid = %v %v %v, want MANUAL_BIDDING %s %v", adGroup["bid_strategy"], adGroup["bid_type"], adGroup["bid_value"], tc.bidType, tc.micros)
			}
		})
	}
}

// Awareness sends no optimization_goal on the campaign or the ad group, with campaign budget
// optimization on or off; Reddit refused IMPRESSIONS (#1191). Other objectives keep theirs.
func TestCreateCampaign_AwarenessSendsNoOptimizationGoal(t *testing.T) {
	for _, tc := range []struct {
		name, objective string
		budgets         *AdGroupBudgets
		campaign        any
		adGroup         any
	}{
		{"awareness, campaign budget", "awareness", nil, nil, nil},
		{"awareness, ad group budgets", "awareness", &AdGroupBudgets{AdGroup: 500}, nil, nil},
		{"traffic, campaign budget", "traffic", nil, "CLICKS", "CLICKS"},
		{"traffic, ad group budgets", "traffic", &AdGroupBudgets{AdGroup: 500}, nil, "CLICKS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &redditBiddingServer{}
			in := redditBiddingInput(tc.objective, 0)
			in.AdGroupBudgets = tc.budgets
			if _, err := s.client(t).CreateCampaign(context.Background(), in); err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			campaign, adGroup, _ := s.snapshot()
			for _, body := range []struct {
				name string
				got  map[string]any
				want any
			}{{"campaign", campaign, tc.campaign}, {"ad group", adGroup, tc.adGroup}} {
				got, has := body.got["optimization_goal"]
				if has != (body.want != nil) || got != body.want {
					t.Errorf("%s optimization_goal = %v (sent %v), want %v", body.name, got, has, body.want)
				}
			}
		})
	}
}

// A manual CPM or CPV bid with CBO on, or a CPM bid outside Reddit's range, is refused before any
// mutating request.
func TestCreateCampaign_ManualCPMRefusedBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		name, objective string
		bid             float64
		budgets         bool
		want            string
	}{
		{"cbo on", "awareness", 5, false, "needs adGroupBudgets"},
		{"below range", "awareness", 2, true, "between 3.50 and 100"},
		{"conversions", "conversions", 5, true, "cannot carry one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &redditBiddingServer{}
			in := redditBiddingInput(tc.objective, tc.bid)
			if tc.budgets {
				in.AdGroupBudgets = &AdGroupBudgets{AdGroup: 500}
			}
			res, err := s.client(t).CreateCampaign(context.Background(), in)
			var pr *domain.PreflightRefusal
			if res != nil || !errors.As(err, &pr) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want a PreflightRefusal containing %q, got %+v, %v", tc.want, res, err)
			}
			if _, _, posts := s.snapshot(); posts != 0 {
				t.Fatalf("%d mutating requests sent before the refusal", posts)
			}
		})
	}
}
