// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const (
	manualAwareness = `,"objective":"awareness","bidding":{"strategy":"manual","bidAmount":5}`
	manualVideo15   = `,"objective":"video_views","videoGoal":"VIDEO_VIEW_15S","bidding":{"strategy":"manual","bidAmount":0.04}`
)

// A manual CPM or CPV15 bid (#943) needs REDDIT_MANUAL_CPM_CPV_ENABLED and per-ad-group budgets;
// off, the CPC-only refusal stands.
func TestRedditManualCPMCPV_Preflight(t *testing.T) {
	t.Setenv(constants.EnvRedditAdGroupBudgetsEnabled, "true")
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct{ name, flag, extra, want string }{
		{"gate off", "", manualAwareness + singleBudgets, "which needs objective \"traffic\""},
		{"no ad-group budgets", "true", manualAwareness, "manual bidding needs adGroupBudgets"},
		{"6-second video", "true", `,"objective":"video_views","videoGoal":"VIDEO_VIEW_6S","bidding":{"strategy":"manual","bidAmount":0.04}` + singleBudgets, "manual bidding needs adGroupBudgets"},
		{"CPM below range", "true", `,"objective":"awareness","bidding":{"strategy":"manual","bidAmount":2}` + singleBudgets, "between 3.50 and 100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditManualCPMCPVEnabled, tc.flag)
			requireConversionEventRefusal(t, d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, adGroupBudgetsCfg(tc.extra)), tc.want)
		})
	}
	t.Setenv(constants.EnvRedditManualCPMCPVEnabled, "true")
	for _, extra := range []string{manualAwareness + singleBudgets, manualVideo15 + singleBudgets} {
		if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, adGroupBudgetsCfg(extra)); !errors.Is(err, domain.ErrPreflightNotApplicable) {
			t.Fatalf("%s: want admitted, got %v", extra, err)
		}
	}
}

// A manual CPM or CPV15 plan is recorded manual with no max_cpc_bid: the bid lever, which reads
// max_cpc_bid as a cost per click, re-bids CPC only. A CPC plan keeps its stamp.
func TestRedditManualCPMCPV_StampsNoMaxCPCBid(t *testing.T) {
	t.Setenv(constants.EnvRedditManualCPMCPVEnabled, "true")
	for _, tc := range []struct {
		name   string
		cfg    redditConfig
		hasBid bool
	}{
		{"awareness CPM", redditConfig{Objective: "awareness", Bidding: &biddingConfig{Strategy: biddingStrategyManual, BidAmount: floatPtr(5)}, AdGroupBudgets: &reddit.AdGroupBudgets{AdGroup: 400}}, false},
		{"traffic CPC", redditConfig{Objective: "traffic", Bidding: &biddingConfig{Strategy: biddingStrategyManual, BidAmount: floatPtr(0.5)}, AdGroupBudgets: &reddit.AdGroupBudgets{AdGroup: 400}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := redditBidPlan(tc.cfg)
			if err != nil {
				t.Fatalf("redditBidPlan: %v", err)
			}
			var c model.Campaign
			plan.stamp(&c)
			if c.BiddingStrategy == nil || *c.BiddingStrategy != model.BiddingManual {
				t.Fatalf("bidding_strategy = %v, want manual", c.BiddingStrategy)
			}
			if (c.MaxCPCBid != nil) != tc.hasBid {
				t.Fatalf("max_cpc_bid = %v, want set=%v", c.MaxCPCBid, tc.hasBid)
			}
		})
	}
}
