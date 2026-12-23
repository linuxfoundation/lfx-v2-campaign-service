// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"math"
	"strings"
	"testing"
)

// C27 part 2 (#1104): viewable CPM on Display, behind GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED
// (passed in as CampaignInput.DisplayViewableCPM), with the bid sent as each ad group's
// cpmBidMicros.

// Two groups under viewable CPM: the first inherits the campaign bid, the second sends its own,
// the campaign sends manualCpm, and no group carries a CPC bid.
func TestCreateDisplayCampaign_ViewableCPMBidOnEveryGroup(t *testing.T) {
	rig, c, base := newDisplayRig(t, twoDisplayGroupImages(t), nil)
	in := twoDisplayGroupInput(base)
	in.DisplayViewableCPM = true
	in.BiddingStrategy = biddingManualCPM
	in.CPMBid = 4
	in.DisplayAdGroups[1].CPMBid = 6.5

	res, err := c.CreateDisplayCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	campaigns := rig.sent("campaigns:mutate")
	if len(campaigns) != 1 || !strings.Contains(campaigns[0], `"manualCpm":{}`) || strings.Contains(campaigns[0], "manualCpc") ||
		strings.Contains(campaigns[0], "maximizeConversions") {
		t.Fatalf("campaign create = %v, want manualCpm alone", campaigns)
	}
	groups := rig.sent("adGroups:mutate")
	if len(groups) != 2 {
		t.Fatalf("adGroups:mutate calls = %d, want 2", len(groups))
	}
	for i, want := range []string{`"cpmBidMicros":4000000`, `"cpmBidMicros":6500000`} {
		if !strings.Contains(groups[i], want) || strings.Contains(groups[i], "cpcBidMicros") {
			t.Errorf("group %d create = %s, want %s and no CPC bid", i+1, groups[i], want)
		}
	}
	var sawBid bool
	for _, s := range res.Steps {
		if strings.Contains(s, "viewable CPM 6.50") {
			sawBid = true
		}
	}
	if !sawBid {
		t.Errorf("Steps do not record the group bid: %v", res.Steps)
	}
}

// The single Display group carries the campaign bid.
func TestCreateDisplayCampaign_ViewableCPMSingleGroup(t *testing.T) {
	rig, c, base := newDisplayRig(t, displayImages(t), nil)
	in := demandGenInput()
	in.DisplayCreative = displayCreativeAt(base)
	in.DisplayViewableCPM = true
	in.BiddingStrategy = biddingManualCPM
	in.CPMBid = 2.4
	if _, err := c.CreateDisplayCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	groups := rig.sent("adGroups:mutate")
	if len(groups) != 1 || !strings.Contains(groups[0], `"cpmBidMicros":2400000`) {
		t.Errorf("ad group create = %v, want cpmBidMicros 2400000", groups)
	}
}

// With the flag on but another strategy, nothing about CPM is sent.
func TestCreateDisplayCampaign_ViewableCPMFlagOnSendsNothingUnasked(t *testing.T) {
	rig, c, base := newDisplayRig(t, displayImages(t), nil)
	in := demandGenInput()
	in.DisplayCreative = displayCreativeAt(base)
	in.DisplayViewableCPM = true
	if _, err := c.CreateDisplayCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	if groups := rig.sent("adGroups:mutate"); len(groups) != 1 || strings.Contains(groups[0], "cpmBidMicros") {
		t.Errorf("ad group create = %v, want no cpmBidMicros", groups)
	}
	if campaigns := rig.sent("campaigns:mutate"); len(campaigns) != 1 || strings.Contains(campaigns[0], "manualCpm") {
		t.Errorf("campaign create = %v, want no manualCpm", campaigns)
	}
}

// Every refusal lands in the pure preflight, before the budget.
func TestPreflight_DisplayViewableCPMRefusals(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	single := func() CampaignInput {
		in := demandGenInput()
		in.DisplayCreative = displayCreativeAt("https://img.example.org")
		return in
	}
	listed := func() CampaignInput {
		return twoDisplayGroupInput("https://img.example.org")
	}
	cases := map[string]struct {
		kind string
		in   CampaignInput
		want string
	}{
		"flag off, manual cpm": {campaignKindDisplay, func() CampaignInput {
			in := single()
			in.BiddingStrategy, in.CPMBid = biddingManualCPM, 4
			return in
		}(), "viewable CPM on Display is off: GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED"},
		"flag off, manual cpm without a bid": {campaignKindDisplay, func() CampaignInput {
			in := single()
			in.BiddingStrategy = biddingManualCPM
			return in
		}(), "viewable CPM is off on this deployment (GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED)"},
		"flag off, group bid only": {campaignKindDisplay, func() CampaignInput {
			in := listed()
			in.DisplayAdGroups[1].CPMBid = 4
			return in
		}(), "GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED"},
		"flag on, manual cpm without a bid": {campaignKindDisplay, func() CampaignInput {
			in := single()
			in.DisplayViewableCPM, in.BiddingStrategy = true, biddingManualCPM
			return in
		}(), "has no CPM bid"},
		"flag on, one listed group without a bid": {campaignKindDisplay, func() CampaignInput {
			in := listed()
			in.DisplayViewableCPM, in.BiddingStrategy = true, biddingManualCPM
			in.DisplayAdGroups[0].CPMBid = 4
			return in
		}(), "Prospecting\" has no CPM bid"},
		"flag on, cpm bid under an automated strategy": {campaignKindDisplay, func() CampaignInput {
			in := single()
			in.DisplayViewableCPM, in.CPMBid = true, 4
			return in
		}(), "a CPM bid is used only by the \"manual-cpm\" bidding strategy"},
		"flag on, group cpm bid under manual cpc": {campaignKindDisplay, func() CampaignInput {
			in := listed()
			in.DisplayViewableCPM, in.DisplayManualCPC, in.BiddingStrategy, in.CPCBid = true, true, biddingManualCPC, 1
			in.DisplayAdGroups[1].CPMBid = 4
			return in
		}(), "a CPM bid is used only by"},
		"flag on, cpc bid under manual cpm": {campaignKindDisplay, func() CampaignInput {
			in := single()
			in.DisplayViewableCPM, in.DisplayManualCPC, in.BiddingStrategy, in.CPMBid, in.CPCBid = true, true, biddingManualCPM, 4, 1
			return in
		}(), "a CPC bid is not used by the \"manual-cpm\" bidding strategy, which bids per thousand viewable impressions"},
		"flag on, group cpc bid under manual cpm": {campaignKindDisplay, func() CampaignInput {
			in := listed()
			in.DisplayViewableCPM, in.DisplayManualCPC, in.BiddingStrategy, in.CPMBid = true, true, biddingManualCPM, 4
			in.DisplayAdGroups[0].CPCBid = 1
			return in
		}(), "a CPC bid is not used by the \"manual-cpm\""},
		"flag on, device modifier under manual cpm": {campaignKindDisplay, func() CampaignInput {
			in := single()
			in.DisplayViewableCPM, in.BiddingStrategy, in.CPMBid = true, biddingManualCPM, 4
			in.DeviceBidModifiers = []DeviceBidModifier{{Device: "MOBILE", BidModifier: 1.2}}
			return in
		}(), "not probed, #1104"},
		"flag on, group bid out of range": {campaignKindDisplay, func() CampaignInput {
			in := listed()
			in.DisplayViewableCPM, in.BiddingStrategy, in.CPMBid = true, biddingManualCPM, 4
			in.DisplayAdGroups[1].CPMBid = 2_500_000
			return in
		}(), "Display ad group 2: google-ads: cpm bid"},
		"flag on, bid not finite": {campaignKindDisplay, func() CampaignInput {
			in := single()
			in.DisplayViewableCPM, in.BiddingStrategy, in.CPMBid = true, biddingManualCPM, math.Inf(1)
			return in
		}(), "cpm bid"},
		"search, manual cpm": {campaignKindSearch, func() CampaignInput {
			in := demandGenInput()
			in.DisplayViewableCPM, in.BiddingStrategy = true, biddingManualCPM
			return in
		}(), "viewable CPM is a Display strategy"},
		"video, manual cpm": {campaignKindVideo, func() CampaignInput {
			in := demandGenInput()
			in.DisplayViewableCPM, in.BiddingStrategy = true, biddingManualCPM
			return in
		}(), "viewable CPM is a Display strategy); omit BiddingStrategy for the channel default, or create a Display campaign"},
		"search, cpm bid": {campaignKindSearch, func() CampaignInput {
			in := demandGenInput()
			in.DisplayViewableCPM, in.CPMBid = true, 4
			return in
		}(), "a CPM bid is not supported on"},
		"demand gen, manual cpm": {campaignKindDemandGen, func() CampaignInput {
			in := demandGenInput()
			in.DisplayViewableCPM, in.BiddingStrategy = true, biddingManualCPM
			return in
		}(), "not supported on"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := c.preflightCampaignKind(tc.kind, tc.in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}

	// The accepted shape, for contrast: flag on, viewable CPM, a bid on every group.
	in := listed()
	in.DisplayViewableCPM, in.BiddingStrategy, in.CPMBid = true, biddingManualCPM, 4
	pf, err := c.preflightCampaignKind(campaignKindDisplay, in)
	if err != nil {
		t.Fatalf("flag on with bids: %v", err)
	}
	for _, g := range pf.displayGroups {
		if g.cpmBidMicros != 4_000_000 || g.cpcBidMicros != 0 {
			t.Errorf("group %q bids = cpm %d cpc %d micros, want the inherited 4000000 and no CPC", g.name, g.cpmBidMicros, g.cpcBidMicros)
		}
	}
	// The live bid strategy change never switches a campaign to viewable CPM.
	if _, err := PlanBidStrategyChange("DISPLAY", biddingManualCPM, 0, 0, false); err == nil {
		t.Error("the live change must refuse viewable CPM on Display")
	}
}
