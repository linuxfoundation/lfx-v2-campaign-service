// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"encoding/json"
	"strings"
	"testing"
)

// C8 (#1002): target ROAS on Demand Gen, behind GOOGLE_ADS_DG_TARGET_ROAS_ENABLED (passed in as
// CampaignInput.DemandGenTargetROAS), sent as the standalone targetRoas strategy.

func dgBiddingJSON(t *testing.T, p biddingPlan) string {
	t.Helper()
	raw, err := json.Marshal(p.fields())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

// With the flag on, target-roas and maximize-conversion-value with a target both render the
// standalone targetRoas and nothing else, so the oneof holds one strategy.
func TestValidateBiddingPlan_DemandGenTargetROASFlagOn(t *testing.T) {
	for _, strategy := range []string{biddingTargetROAS, biddingMaximizeConversionValue} {
		in := CampaignInput{BiddingStrategy: strategy, TargetROAS: 4, DemandGenTargetROAS: true}
		plan, err := validateBiddingPlan(campaignKindDemandGen, "1234567890", in)
		if err != nil {
			t.Fatalf("%s: %v", strategy, err)
		}
		if got := dgBiddingJSON(t, plan); got != `{"targetRoas":{"targetRoas":4}}` {
			t.Errorf("%s: bidding = %s, want only the standalone targetRoas", strategy, got)
		}
		if !strings.Contains(plan.describe(), "target ROAS 4") {
			t.Errorf("%s: describe = %q, want it to name the target", strategy, plan.describe())
		}
	}
	// No target: maximize-conversion-value sends what it sent before C8.
	plan, err := validateBiddingPlan(campaignKindDemandGen, "1234567890",
		CampaignInput{BiddingStrategy: biddingMaximizeConversionValue, DemandGenTargetROAS: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := dgBiddingJSON(t, plan); got != `{"maximizeConversionValue":{}}` {
		t.Errorf("no-target bidding = %s, want the unchanged maximizeConversionValue", got)
	}
	// A strategy outside the set is refused with a message that does not call target ROAS off
	// while listing it.
	_, err = validateBiddingPlan(campaignKindDemandGen, "1234567890",
		CampaignInput{BiddingStrategy: biddingManualCPC, DemandGenTargetROAS: true})
	if err == nil || strings.Contains(err.Error(), "is off") || !strings.Contains(err.Error(), "target-roas") {
		t.Errorf("manual-cpc on Demand Gen (flag on): err = %v, want a refusal listing target-roas without calling it off", err)
	}
	// target-roas still requires its target.
	if _, err := validateBiddingPlan(campaignKindDemandGen, "1234567890",
		CampaignInput{BiddingStrategy: biddingTargetROAS, DemandGenTargetROAS: true}); err == nil {
		t.Error("target-roas with no target must be refused")
	}
}

// With the flag off Demand Gen refuses as before, and the flag changes nothing on other channels.
func TestValidateBiddingPlan_DemandGenTargetROASFlagOff(t *testing.T) {
	for _, in := range []CampaignInput{
		{BiddingStrategy: biddingTargetROAS, TargetROAS: 4},
		{BiddingStrategy: biddingMaximizeConversionValue, TargetROAS: 4},
	} {
		if _, err := validateBiddingPlan(campaignKindDemandGen, "1234567890", in); err == nil ||
			!strings.Contains(err.Error(), "GOOGLE_ADS_DG_TARGET_ROAS_ENABLED") {
			t.Errorf("%s: err = %v, want the refusal naming the flag", in.BiddingStrategy, err)
		}
	}
	// Performance Max keeps the folded form whatever the flag says.
	plan, err := validateBiddingPlan(campaignKindPerformanceMax, "1234567890",
		CampaignInput{BiddingStrategy: biddingTargetROAS, TargetROAS: 4, DemandGenTargetROAS: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := dgBiddingJSON(t, plan); got != `{"maximizeConversionValue":{"targetRoas":4}}` {
		t.Errorf("PMax bidding = %s, want the folded form", got)
	}
}

// The live change shares the set: with the flag on a Demand Gen campaign takes target-roas with
// the standalone payload and the target_roas mask, and lists it as allowed; off, it is refused.
func TestPlanBidStrategyChange_DemandGenTargetROAS(t *testing.T) {
	plan, err := PlanBidStrategyChange("DEMAND_GEN", "target-roas", 0, 4, true)
	if err != nil {
		t.Fatalf("flag on: %v", err)
	}
	f := plan.plan.fields()
	if got := bidStrategyUpdateMask(f); got != "target_roas.target_roas" {
		t.Errorf("mask = %q, want target_roas.target_roas", got)
	}
	raw, _ := json.Marshal(campaignBidStrategyUpdate{ResourceName: "customers/1/campaigns/2", biddingFields: f})
	if !strings.Contains(string(raw), `"targetRoas":{"targetRoas":4}`) || strings.Contains(string(raw), "maximizeConversionValue") {
		t.Errorf("update body = %s, want the standalone targetRoas only", raw)
	}
	if plan.Strategy() != "target-roas" || plan.TargetROAS() != 4 {
		t.Errorf("plan = %s/%v, want target-roas/4", plan.Strategy(), plan.TargetROAS())
	}
	// Read back as Google stores it (TARGET_ROAS), the plan already matches, so a repeat writes nothing.
	if !plan.Matches(&BidStrategyState{Strategy: "target-roas", TargetROAS: 4, GoogleType: googleBiddingTargetROAS}) {
		t.Error("a campaign already on TARGET_ROAS 4 must match the plan")
	}
	if !strings.Contains(strings.Join(AllowedBidStrategies("DEMAND_GEN", true), ","), "target-roas") {
		t.Errorf("allowed (flag on) = %v, want target-roas listed", AllowedBidStrategies("DEMAND_GEN", true))
	}

	if _, err := PlanBidStrategyChange("DEMAND_GEN", "target-roas", 0, 4, false); err == nil {
		t.Error("flag off: target-roas on Demand Gen must be refused")
	}
	if _, err := PlanBidStrategyChange("DEMAND_GEN", "maximize-conversion-value", 0, 4, false); err == nil {
		t.Error("flag off: a target ROAS on Demand Gen must be refused")
	}
	if strings.Contains(strings.Join(AllowedBidStrategies("DEMAND_GEN", false), ","), "target-roas") {
		t.Error("flag off: target-roas must not be listed on Demand Gen")
	}
}
