// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// TestCreateCampaign_DefaultBidPayloadUnchanged pins today's campaign and ad group bodies byte for
// byte (#880): with no BidStrategy, automatic and manual CPC creates send exactly what they did
// before campaign bid strategies existed.
func TestCreateCampaign_DefaultBidPayloadUnchanged(t *testing.T) {
	const adGroupTail = `"configured_status":"PAUSED","conversion_pixel_id":"t2_pixel_from_conn","end_time":"2026-08-31T00:00:00+00:00","name":"Events | Open Source Summit | US | Intent | Communities + Keywords",`
	const targeting = `"start_time":"2026-08-01T00:00:00+00:00","targeting":{"expand_targeting":true,"geolocations":["US"],"locations":["FEED","COMMENTS_PAGE"],"platforms":["ALL"]}}`
	for _, tc := range []struct {
		name              string
		in                CampaignInput
		campaign, adGroup string
	}{
		{
			name:     "manual CPC on traffic",
			in:       redditBiddingInput("traffic", 0.75),
			campaign: `{"bid_strategy":"MANUAL_BIDDING","bid_type":"CPC","configured_status":"PAUSED","conversion_pixel_id":"t2_pixel_from_conn","end_time":"2026-08-31T00:00:00+00:00","goal_type":"LIFETIME_SPEND","goal_value":500000000,"is_campaign_budget_optimization":true,"name":"Events | Open Source Summit | NA | Traffic | Intent | Social | tlf | ToFU","objective":"CLICKS","optimization_goal":"CLICKS","start_time":"2026-08-01T00:00:00+00:00"}`,
			adGroup:  `{"bid_strategy":"MANUAL_BIDDING","bid_type":"CPC","bid_value":750000,"campaign_id":"camp_123",` + adGroupTail + `"optimization_goal":"CLICKS",` + targeting,
		},
		{
			name:     "automatic conversions",
			in:       redditBiddingInput("conversions", 0),
			campaign: `{"bid_strategy":"BIDLESS","bid_type":"CPM","configured_status":"PAUSED","conversion_pixel_id":"t2_pixel_from_conn","end_time":"2026-08-31T00:00:00+00:00","goal_type":"LIFETIME_SPEND","goal_value":500000000,"is_campaign_budget_optimization":true,"name":"Events | Open Source Summit | NA | Conversions | Intent | Social | tlf | ToFU","objective":"CONVERSIONS","optimization_goal":"PURCHASE","start_time":"2026-08-01T00:00:00+00:00","view_through_conversion_type":"SEVEN_DAY_CLICKS_ONE_DAY_VIEW"}`,
			adGroup:  `{"bid_strategy":"BIDLESS","bid_type":"CPM","campaign_id":"camp_123",` + adGroupTail + `"optimization_goal":"PURCHASE",` + targeting,
		},
		{
			name:     "automatic awareness",
			in:       redditBiddingInput("awareness", 0),
			campaign: `{"bid_strategy":"BIDLESS","bid_type":"CPM","configured_status":"PAUSED","conversion_pixel_id":"t2_pixel_from_conn","end_time":"2026-08-31T00:00:00+00:00","goal_type":"LIFETIME_SPEND","goal_value":500000000,"is_campaign_budget_optimization":true,"name":"Events | Open Source Summit | NA | Awareness | Intent | Social | tlf | ToFU","objective":"IMPRESSIONS","optimization_goal":"IMPRESSIONS","start_time":"2026-08-01T00:00:00+00:00"}`,
			adGroup:  `{"bid_strategy":"BIDLESS","bid_type":"CPM","campaign_id":"camp_123",` + adGroupTail + `"optimization_goal":"IMPRESSIONS",` + targeting,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &redditBiddingServer{}
			if _, err := s.client(t).CreateCampaign(context.Background(), tc.in); err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			campaign, adGroup, _ := s.snapshot()
			if got, _ := json.Marshal(campaign); string(got) != tc.campaign {
				t.Errorf("campaign body changed:\n got %s\nwant %s", got, tc.campaign)
			}
			if got, _ := json.Marshal(adGroup); string(got) != tc.adGroup {
				t.Errorf("ad group body changed:\n got %s\nwant %s", got, tc.adGroup)
			}
		})
	}
}

// TestCreateCampaign_CampaignBidStrategyPayload: under campaign budget optimization the strategy and
// the objective's bid type go on the campaign and the ad group, and bid_value on the campaign only.
func TestCreateCampaign_CampaignBidStrategyPayload(t *testing.T) {
	for _, tc := range []struct {
		objective, strategy, bidType string
		amount                       float64
		micros                       float64
	}{
		{"traffic", BidStrategyTargetCost, "CPC", 1.25, 1250000},
		{"traffic", BidStrategyCostCap, "CPC", 2, 2000000},
		{"awareness", BidStrategyTargetCost, "CPM", 6.5, 6500000},
		{"conversions", BidStrategyCostCap, "CPM", 40, 40000000},
		{"", BidStrategyTargetCost, "CPM", 25, 25000000}, // the default objective, conversions
	} {
		t.Run(tc.objective+"/"+tc.strategy, func(t *testing.T) {
			s := &redditBiddingServer{}
			in := redditBiddingInput(tc.objective, 0)
			in.BidStrategy, in.BidValue = tc.strategy, tc.amount
			if _, err := s.client(t).CreateCampaign(context.Background(), in); err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			campaign, adGroup, _ := s.snapshot()
			for name, body := range map[string]map[string]any{"campaign": campaign, "ad group": adGroup} {
				if body["bid_strategy"] != tc.strategy || body["bid_type"] != tc.bidType {
					t.Errorf("%s: bid_strategy=%v bid_type=%v, want %s/%s", name, body["bid_strategy"], body["bid_type"], tc.strategy, tc.bidType)
				}
			}
			if campaign["bid_value"] != tc.micros {
				t.Errorf("campaign bid_value = %v, want %v", campaign["bid_value"], tc.micros)
			}
			if v, has := adGroup["bid_value"]; has {
				t.Errorf("ad group sent bid_value %v; under CBO it belongs to the campaign", v)
			}
		})
	}
}

// TestCreateCampaign_CampaignBidStrategyRefusalsSendNoMutation: every refused combination is a
// preflight refusal raised before any mutating request.
func TestCreateCampaign_CampaignBidStrategyRefusalsSendNoMutation(t *testing.T) {
	for _, tc := range []struct {
		name, objective, strategy, want string
		amount, manual                  float64
	}{
		{"unknown strategy", "traffic", "MANUAL_BIDDING", "is not one of TARGET_CPX, MAXIMIZE_VOLUME", 1, 0},
		{"amount without strategy", "traffic", "", "is not one of", 1, 0},
		{"video objective", "video_views", BidStrategyTargetCost, "offered only with objective awareness, traffic, conversions", 1, 0},
		{"unknown objective", "reach", BidStrategyTargetCost, "unsupported Reddit objective", 1, 0},
		{"zero amount", "traffic", BidStrategyCostCap, "greater than zero", 0, 0},
		{"sub-micro amount", "traffic", BidStrategyCostCap, "not a whole number of micro-units", 1.0000001, 0},
		{"with a manual bid", "traffic", BidStrategyTargetCost, "cannot both be set", 1, 0.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &redditBiddingServer{}
			in := redditBiddingInput(tc.objective, tc.manual)
			in.BidStrategy, in.BidValue = tc.strategy, tc.amount
			in.VideoGoal = "VIDEO_VIEW_6S" // read only by video_views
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

func TestResolveCampaignBidStrategy(t *testing.T) {
	got, micros, err := ResolveCampaignBidStrategy("awareness", BidStrategyTargetCost, 3.5)
	if err != nil || got != BidStrategyTargetCost || micros != 3500000 {
		t.Fatalf("got %q %d %v", got, micros, err)
	}
	// Exact spelling: the dispatcher maps its own names to these, so a case variant is refused.
	if _, _, err := ResolveCampaignBidStrategy("traffic", "target_cpx", 1); err == nil {
		t.Fatal("a case variant of TARGET_CPX was accepted")
	}
	if _, _, err := ResolveCampaignBidStrategy("traffic", BidStrategyCostCap, 2_000_000); !errors.Is(err, ErrBidAmountInvalid) {
		t.Fatalf("an amount above the ceiling: err = %v, want ErrBidAmountInvalid", err)
	}
}
