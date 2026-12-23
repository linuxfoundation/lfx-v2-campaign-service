// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"strings"
	"testing"
)

// C9 (#1006): manual CPC on Display, behind GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED (passed in as
// CampaignInput.DisplayManualCPC), with the bid sent as each ad group's cpcBidMicros.

// Two groups under manual CPC: the first inherits the campaign bid, the second sends its own, and
// the campaign bids manualCpc.
func TestCreateDisplayCampaign_ManualCPCBidOnEveryGroup(t *testing.T) {
	rig, c, base := newDisplayRig(t, twoDisplayGroupImages(t), nil)
	in := twoDisplayGroupInput(base)
	in.DisplayManualCPC = true
	in.BiddingStrategy = biddingManualCPC
	in.CPCBid = 1.5
	in.DisplayAdGroups[1].CPCBid = 2.25

	res, err := c.CreateDisplayCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	campaigns := rig.sent("campaigns:mutate")
	if len(campaigns) != 1 || !strings.Contains(campaigns[0], `"manualCpc":{}`) {
		t.Fatalf("campaign create = %v, want manualCpc", campaigns)
	}
	groups := rig.sent("adGroups:mutate")
	if len(groups) != 2 {
		t.Fatalf("adGroups:mutate calls = %d, want 2", len(groups))
	}
	for i, want := range []string{`"cpcBidMicros":1500000`, `"cpcBidMicros":2250000`} {
		if !strings.Contains(groups[i], want) {
			t.Errorf("group %d create = %s, want %s", i+1, groups[i], want)
		}
	}
	var sawBid bool
	for _, s := range res.Steps {
		if strings.Contains(s, "max CPC 2.25") {
			sawBid = true
		}
	}
	if !sawBid {
		t.Errorf("Steps do not record the group bid: %v", res.Steps)
	}
}

// The single Display group carries the campaign bid.
func TestCreateDisplayCampaign_ManualCPCSingleGroup(t *testing.T) {
	rig, c, base := newDisplayRig(t, displayImages(t), nil)
	in := demandGenInput()
	in.DisplayCreative = displayCreativeAt(base)
	in.DisplayManualCPC = true
	in.BiddingStrategy = biddingManualCPC
	in.CPCBid = 0.8
	if _, err := c.CreateDisplayCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	groups := rig.sent("adGroups:mutate")
	if len(groups) != 1 || !strings.Contains(groups[0], `"cpcBidMicros":800000`) {
		t.Errorf("ad group create = %v, want cpcBidMicros 800000", groups)
	}
}

// An automated Display create sends no cpcBidMicros, so every existing payload is unchanged.
func TestCreateDisplayCampaign_AutomatedSendsNoBid(t *testing.T) {
	rig, c, base := newDisplayRig(t, displayImages(t), nil)
	in := demandGenInput()
	in.DisplayCreative = displayCreativeAt(base)
	in.DisplayManualCPC = true
	if _, err := c.CreateDisplayCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	if groups := rig.sent("adGroups:mutate"); len(groups) != 1 || strings.Contains(groups[0], "cpcBidMicros") {
		t.Errorf("ad group create = %v, want no cpcBidMicros", groups)
	}
}

// Every refusal lands in the pure preflight, before the budget.
func TestPreflight_DisplayManualCPCRefusals(t *testing.T) {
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
		in   CampaignInput
		want string
	}{
		"flag off, manual cpc": {func() CampaignInput {
			in := single()
			in.BiddingStrategy, in.CPCBid = biddingManualCPC, 1
			return in
		}(), "a CPC bid is not supported on Display Campaign on this deployment (manual CPC on Display is off: GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED)"},
		"flag off, manual cpc without a bid": {func() CampaignInput {
			in := single()
			in.BiddingStrategy = biddingManualCPC
			return in
		}(), "GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED"},
		"flag on, manual cpc without a bid": {func() CampaignInput {
			in := single()
			in.DisplayManualCPC, in.BiddingStrategy = true, biddingManualCPC
			return in
		}(), "has no CPC bid"},
		"flag on, one listed group without a bid": {func() CampaignInput {
			in := listed()
			in.DisplayManualCPC, in.BiddingStrategy = true, biddingManualCPC
			in.DisplayAdGroups[0].CPCBid = 1
			return in
		}(), "Prospecting\" has no CPC bid"},
		"flag on, bid under an automated strategy": {func() CampaignInput {
			in := single()
			in.DisplayManualCPC, in.CPCBid = true, 1
			return in
		}(), "a CPC bid is ignored by"},
		"flag on, group bid under an automated strategy": {func() CampaignInput {
			in := listed()
			in.DisplayManualCPC = true
			in.DisplayAdGroups[1].CPCBid = 1
			return in
		}(), "a CPC bid is ignored by"},
		"flag on, group bid out of range": {func() CampaignInput {
			in := listed()
			in.DisplayManualCPC, in.BiddingStrategy, in.CPCBid = true, biddingManualCPC, 1
			in.DisplayAdGroups[1].CPCBid = 2_500_000
			return in
		}(), "Display ad group 2"},
		// Flag off, only a group bid: the refusal names the flag and does not advise manual-cpc,
		// which the flag would then refuse.
		"flag off, group bid only": {func() CampaignInput {
			in := listed()
			in.DisplayAdGroups[1].CPCBid = 1
			return in
		}(), "manual CPC on Display is off: GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := c.preflightCampaignKind(campaignKindDisplay, tc.in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}

	// The accepted shape, for contrast: flag on, manual CPC, a bid on every group.
	in := listed()
	in.DisplayManualCPC, in.BiddingStrategy, in.CPCBid = true, biddingManualCPC, 1
	pf, err := c.preflightCampaignKind(campaignKindDisplay, in)
	if err != nil {
		t.Fatalf("flag on with bids: %v", err)
	}
	for _, g := range pf.displayGroups {
		if g.cpcBidMicros != 1_000_000 {
			t.Errorf("group %q bid = %d micros, want the inherited 1000000", g.name, g.cpcBidMicros)
		}
	}
	// The live bid strategy change still never switches Display to manual CPC.
	if _, err := PlanBidStrategyChange("DISPLAY", biddingManualCPC, 0, 0, false); err == nil {
		t.Error("the live change must keep refusing manual CPC on Display")
	}
}
