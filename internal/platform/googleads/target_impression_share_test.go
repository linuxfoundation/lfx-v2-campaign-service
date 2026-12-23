// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"strings"
	"testing"
)

// C27 (#1093): target impression share on Search, behind GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED
// (passed in as CampaignInput.TargetImpressionShare).

func tisInput() CampaignInput {
	return CampaignInput{BiddingStrategy: biddingTargetImpressionShare, TargetImpressionShare: true,
		ImpressionShareLocation: "Absolute-Top-Of-Page", ImpressionSharePercent: 72.5, MaxCPCBidLimit: 3.1}
}

// With the flag on, the strategy renders targetImpressionShare alone, with the enum, the fraction
// in micros and the ceiling in micros, and the step line names all three.
func TestValidateBiddingPlan_TargetImpressionShareFlagOn(t *testing.T) {
	plan, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, tisInput())
	if err != nil {
		t.Fatal(err)
	}
	want := `{"targetImpressionShare":{"location":"ABSOLUTE_TOP_OF_PAGE","locationFractionMicros":725000,"cpcBidCeilingMicros":3100000}}`
	if got := dgBiddingJSON(t, plan); got != want {
		t.Errorf("bidding = %s, want %s", got, want)
	}
	if d := plan.describe(); !strings.Contains(d, "72.5% ABSOLUTE_TOP_OF_PAGE") || !strings.Contains(d, "max CPC 3.10") {
		t.Errorf("describe = %q, want the share, location and ceiling", d)
	}
}

// Off, the strategy is refused on Search naming the flag; on, it is still refused off Search
// and by the live bid strategy change.
func TestValidateBiddingPlan_TargetImpressionShareGated(t *testing.T) {
	in := tisInput()
	in.TargetImpressionShare = false
	if _, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, in); err == nil ||
		!strings.Contains(err.Error(), "GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED") ||
		!strings.Contains(err.Error(), "choose another Search strategy") || strings.Contains(err.Error(), "create a Search campaign") {
		t.Errorf("flag off: err = %v, want the refusal naming the flag and a Search remedy", err)
	}
	for _, kind := range []string{campaignKindDisplay, campaignKindDemandGen, campaignKindPerformanceMax, campaignKindVideo} {
		if _, err := validateBiddingPlan(kind, biddingTestCustomer, tisInput()); err == nil || !strings.Contains(err.Error(), "not supported on") {
			t.Errorf("%s: err = %v, want the channel refusal", kind, err)
		}
	}
	if _, err := PlanBidStrategyChange("SEARCH", biddingTargetImpressionShare, 0, 0, false); err == nil ||
		!strings.Contains(err.Error(), "not offered") {
		t.Errorf("live change: err = %v, want the not-offered refusal", err)
	}
}

// Each field is required under the strategy, bounded, and refused under any other strategy.
func TestValidateBiddingPlan_TargetImpressionShareFields(t *testing.T) {
	for name, tc := range map[string]struct {
		mut  func(*CampaignInput)
		want string
	}{
		"no location":      {func(in *CampaignInput) { in.ImpressionShareLocation = "" }, "requires impressionShareLocation"},
		"bad location":     {func(in *CampaignInput) { in.ImpressionShareLocation = "sidebar" }, "requires impressionShareLocation"},
		"no percent":       {func(in *CampaignInput) { in.ImpressionSharePercent = 0 }, "between 1 and 100"},
		"percent over 100": {func(in *CampaignInput) { in.ImpressionSharePercent = 101 }, "between 1 and 100"},
		"fraction":         {func(in *CampaignInput) { in.ImpressionSharePercent = 0.65 }, "between 1 and 100"},
		"no ceiling":       {func(in *CampaignInput) { in.MaxCPCBidLimit = 0 }, "requires maxCpcBidLimit"},
		"ceiling too big":  {func(in *CampaignInput) { in.MaxCPCBidLimit = maxCPCBid + 1 }, "maxCpcBidLimit"},
		"with a cpc bid":   {func(in *CampaignInput) { in.CPCBid = 1 }, "CPC bid is ignored"},
		"under manual cpc": {func(in *CampaignInput) { in.BiddingStrategy = biddingManualCPC }, "used only by"},
		"under manual cpc, flag off": {func(in *CampaignInput) {
			in.BiddingStrategy, in.TargetImpressionShare = biddingManualCPC, false
		}, "off on this deployment"},
		"ceiling below min": {func(in *CampaignInput) { in.MaxCPCBidLimit = 0.001 }, "maxCpcBidLimit"},
		"negative ceiling":  {func(in *CampaignInput) { in.MaxCPCBidLimit = -1 }, "maxCpcBidLimit"},
		"device modifier": {func(in *CampaignInput) {
			in.DeviceBidModifiers = []DeviceBidModifier{{Device: "MOBILE", BidModifier: 1.2}}
		}, "device bid modifier"},
		"keyword cpc bid":  {func(in *CampaignInput) { in.Keywords = []Keyword{{Text: "kubecon", MatchType: "EXACT", CPCBid: 1}} }, "keyword CPC bid"},
		"ad group cpc bid": {func(in *CampaignInput) { in.AdGroups = []AdGroupSpec{{Name: "A", CPCBid: 1}} }, "CPC bid is ignored"},
	} {
		in := tisInput()
		tc.mut(&in)
		if _, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, in); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

// The percent bounds are inclusive.
func TestValidateBiddingPlan_TargetImpressionSharePercentBounds(t *testing.T) {
	for _, p := range []float64{1, 100} {
		in := tisInput()
		in.ImpressionSharePercent = p
		if _, err := validateBiddingPlan(campaignKindSearch, biddingTestCustomer, in); err != nil {
			t.Errorf("percent %v: %v", p, err)
		}
	}
}

// The preflight refuses an off flag before the budget, through the create path.
func TestPreflight_TargetImpressionShareFlagOff(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	in := sampleInput()
	in.BiddingStrategy = biddingTargetImpressionShare
	in.ImpressionShareLocation, in.ImpressionSharePercent, in.MaxCPCBidLimit = "top-of-page", 50, 2
	if _, err := c.preflightCampaignKind(CampaignKindSearch, in); err == nil || !strings.Contains(err.Error(), "GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED") {
		t.Errorf("err = %v, want the flag refusal", err)
	}
	in.TargetImpressionShare = true
	if _, err := c.preflightCampaignKind(CampaignKindSearch, in); err != nil {
		t.Errorf("flag on: %v", err)
	}
}
