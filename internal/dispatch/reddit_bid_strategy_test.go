// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

func TestRedditBidStrategies_PreflightRefusesWhileTheDeploymentGateIsOff(t *testing.T) {
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, flag := range []string{"", "TRUE", "1"} { // anything but the exact "true" fails closed
		t.Setenv(constants.EnvRedditBidStrategiesEnabled, flag)
		for _, strategy := range []string{"targetCost", "costCap"} {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds,
				conversionEventCfg(`,"objective":"traffic","bidding":{"strategy":"`+strategy+`","bidAmount":1.5}`))
			requireConversionEventRefusal(t, err, constants.EnvRedditBidStrategiesEnabled)
		}
	}
	// Automatic and manual are untouched by the gate.
	t.Setenv(constants.EnvRedditAdGroupBudgetsEnabled, "true")
	for _, extra := range []string{``, `,"objective":"traffic","bidding":{"strategy":"manual","bidAmount":0.75}` + singleBudgets} {
		if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, adGroupBudgetsCfg(extra)); !errors.Is(err, domain.ErrPreflightNotApplicable) {
			t.Fatalf("%s with the gate off: want admitted, got %v", extra, err)
		}
	}
}

func TestRedditBidStrategies_PreflightRules(t *testing.T) {
	t.Setenv(constants.EnvRedditBidStrategiesEnabled, "true")
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct{ name, extra, want string }{
		{"target cost without amount", `,"bidding":{"strategy":"targetCost"}`, `strategy "targetCost" requires bidAmount, the target cost per result`},
		{"cost cap without amount", `,"bidding":{"strategy":"costCap"}`, `strategy "costCap" requires bidAmount, the most to pay per result`},
		{"null amount", `,"bidding":{"strategy":"costCap","bidAmount":null}`, "bidAmount must be a number"},
		{"zero amount", `,"bidding":{"strategy":"targetCost","bidAmount":0}`, "bidAmount must be greater than zero"},
		{"sub-micro amount", `,"bidding":{"strategy":"targetCost","bidAmount":1.0000001}`, "not a whole number of micro-units"},
		{"over the ceiling", `,"bidding":{"strategy":"costCap","bidAmount":2000000}`, "exceeds the maximum"},
		{"video objective", `,"objective":"video_views","videoGoal":"VIDEO_VIEW_6S","bidding":{"strategy":"targetCost","bidAmount":1}`, "a target cost is offered only with objective awareness, conversions;"},
		{"target cost on traffic", `,"objective":"traffic","bidding":{"strategy":"targetCost","bidAmount":1.25}`, "does not support a target cost with objective traffic"},  // #1192
		{"cost cap on conversions", `,"objective":"conversions","bidding":{"strategy":"costCap","bidAmount":20}`, "does not support a cost cap with objective conversions"}, // #1196
		{"cost cap on the default objective", `,"bidding":{"strategy":"costCap","bidAmount":20}`, "does not support a cost cap with objective conversions"},
		{"case variant strategy", `,"bidding":{"strategy":"TargetCost","bidAmount":1}`, `"automatic", "manual", "targetCost" or "costCap"`},
		{"reddit enum spelling", `,"bidding":{"strategy":"TARGET_CPX","bidAmount":1}`, `"automatic", "manual", "targetCost" or "costCap"`},
		{"manual with the landing-page goal", `,"objective":"traffic","trafficGoal":"LANDING_PAGE_VISIT","bidding":{"strategy":"manual","bidAmount":0.75}`, "cannot be used with trafficGoal LANDING_PAGE_VISIT"},
		{"manual stays traffic-only", `,"objective":"awareness","bidding":{"strategy":"manual","bidAmount":1}`, `needs objective "traffic"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(tc.extra))
			requireConversionEventRefusal(t, err, tc.want)
		})
	}
	for _, extra := range []string{
		`,"bidding":{"strategy":"targetCost","bidAmount":25}`, // the default objective, conversions
		`,"objective":"awareness","bidding":{"strategy":"costCap","bidAmount":6.5}`,
		`,"objective":"traffic","bidding":{"strategy":"costCap","bidAmount":1.25}`,
	} {
		if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(extra)); !errors.Is(err, domain.ErrPreflightNotApplicable) {
			t.Fatalf("%s with the gate on: want admitted, got %v", extra, err)
		}
	}
}

// The strategy goes on the campaign and EVERY ad group — both of a split subreddit + keyword
// create — and the amount on the campaign only, as Reddit's spec puts it under CBO.
func TestRedditBidStrategies_DispatchSendsTheStrategyOnCampaignAndEveryAdGroup(t *testing.T) {
	t.Setenv(constants.EnvRedditBidStrategiesEnabled, "true")
	for _, tc := range []struct {
		name, extra, strategy, bidType string
		micros                         float64
	}{
		{"cost cap, traffic, split", `,"objective":"traffic","keywords":["kubernetes operators"],"bidding":{"strategy":"costCap","bidAmount":1.25}`, reddit.BidStrategyCostCap, "CPC", 1250000},
		{"target cost, awareness", `,"objective":"awareness","bidding":{"strategy":"targetCost","bidAmount":6.5}`, reddit.BidStrategyTargetCost, "CPM", 6500000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &attributionAPI{}
			camp, err := a.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, conversionEventCfg(commentsImage+tc.extra))
			if err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.campaign["bid_strategy"] != tc.strategy || a.campaign["bid_type"] != tc.bidType || a.campaign["bid_value"] != tc.micros {
				t.Fatalf("campaign bid_strategy=%v bid_type=%v bid_value=%v, want %s/%s/%v", a.campaign["bid_strategy"], a.campaign["bid_type"], a.campaign["bid_value"], tc.strategy, tc.bidType, tc.micros)
			}
			if tc.name == "cost cap, traffic, split" && len(a.adGroups) != 2 {
				t.Fatalf("%d ad groups, want the split create's 2", len(a.adGroups))
			}
			for i, ag := range a.adGroups {
				if ag["bid_strategy"] != tc.strategy || ag["bid_type"] != tc.bidType {
					t.Errorf("ad group %d: bid_strategy=%v bid_type=%v, want %s/%s", i, ag["bid_strategy"], ag["bid_type"], tc.strategy, tc.bidType)
				}
				if v, has := ag["bid_value"]; has {
					t.Errorf("ad group %d sent bid_value %v; under CBO it is the campaign's", i, v)
				}
			}
			// Recorded automatic, with no max_cpc_bid: Reddit sets every bid toward the target.
			if camp == nil || camp.BiddingStrategy == nil || *camp.BiddingStrategy != model.BiddingAutomatic || camp.MaxCPCBid != nil {
				t.Fatalf("row bidding = %+v / %v, want automatic and no max_cpc_bid", camp.BiddingStrategy, camp.MaxCPCBid)
			}
		})
	}
}

// Dispatch re-checks for any path that skipped PreflightCreate, before any upstream request.
func TestRedditBidStrategies_DispatchRefusesBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra, want string }{
		{"gate off", "", `,"objective":"traffic","bidding":{"strategy":"targetCost","bidAmount":1}`, constants.EnvRedditBidStrategiesEnabled},
		{"target cost on traffic", "true", `,"objective":"traffic","bidding":{"strategy":"targetCost","bidAmount":1}`, "does not support a target cost"}, // #1192
		{"cost cap on conversions", "true", `,"bidding":{"strategy":"costCap","bidAmount":20}`, "does not support a cost cap"},                           // #1196
		{"video objective", "true", `,"objective":"video_views","videoGoal":"VIDEO_VIEW_6S","bidding":{"strategy":"costCap","bidAmount":1}`, "offered only with objective"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditBidStrategiesEnabled, tc.flag)
			a := &attributionAPI{}
			camp, err := a.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, conversionEventCfg(commentsImage+tc.extra))
			if camp != nil {
				t.Fatalf("no campaign may be returned, got %+v", camp)
			}
			requirePreCreate(t, err)
			requireConversionEventRefusal(t, err, tc.want)
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.requests != 0 {
				t.Fatalf("%d Reddit requests were sent before the refusal", a.requests)
			}
		})
	}
}

// A stored config_snapshot keeps the strategy and amount and replays through the same rules.
func TestRedditBidStrategies_ConfigSnapshotReplays(t *testing.T) {
	t.Setenv(constants.EnvRedditBidStrategiesEnabled, "true")
	for strategy, objective := range map[string]string{"targetCost": "conversions", "costCap": "traffic"} {
		var cfg redditConfig
		mustDecode(t, conversionEventCfg(`,"objective":"`+objective+`","bidding":{"strategy":"`+strategy+`","bidAmount":1.25}`), "redditConfig", &cfg)
		snapshot := campaignFromReddit(context.Background(), &reddit.CampaignResult{}, cfg).ConfigSnapshot
		replay := json.RawMessage(`{"redditConfig":` + string(snapshot) + `}`)
		if err := checkBiddingShape(replay, "redditConfig"); err != nil {
			t.Fatalf("snapshot %s: %v", snapshot, err)
		}
		var again redditConfig
		mustDecode(t, replay, "redditConfig", &again)
		plan, err := redditBidPlan(again)
		if err != nil {
			t.Fatalf("snapshot %s does not replay: %v", snapshot, err)
		}
		if plan.redditBidStrategy != redditCampaignBidStrategies[strategy] || plan.redditBidValue != 1.25 {
			t.Fatalf("replayed %+v, want %s at 1.25", plan, strategy)
		}
	}
}
