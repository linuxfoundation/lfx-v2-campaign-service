// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import "testing"

// TestPlanBidStrategyChange_MaskPerChannel pins the update mask and payload each strategy sends,
// including the standalone target_cpa on Display and Demand Gen (bidding.go's targetCPA).
func TestPlanBidStrategyChange_MaskPerChannel(t *testing.T) {
	cases := []struct {
		channel, strategy string
		cpa, roas         float64
		wantMask          string
	}{
		{"SEARCH", "manual-cpc", 0, 0, "manual_cpc"},
		{"SEARCH", "maximize-clicks", 0, 0, "target_spend"},
		{"SEARCH", "target-cpa", 10, 0, "maximize_conversions.target_cpa_micros"},
		{"SEARCH", "maximize-conversions", 0, 0, "maximize_conversions.target_cpa_micros"},
		{"DISPLAY", "target-cpa", 10, 0, "target_cpa.target_cpa_micros"},
		{"PERFORMANCE_MAX", "target-roas", 0, 4, "maximize_conversion_value.target_roas"},
	}
	for _, tc := range cases {
		plan, err := PlanBidStrategyChange(tc.channel, tc.strategy, tc.cpa, tc.roas)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.channel, tc.strategy, err)
		}
		if got := bidStrategyUpdateMask(plan.plan.fields()); got != tc.wantMask {
			t.Errorf("%s %s: mask = %q, want %q", tc.channel, tc.strategy, got, tc.wantMask)
		}
	}
}

// TestPlanBidStrategyChange_RefusesWhatCreateRefuses reuses the create path's rules: no new ones.
func TestPlanBidStrategyChange_RefusesWhatCreateRefuses(t *testing.T) {
	cases := []struct {
		channel, strategy string
		cpa, roas         float64
	}{
		{"PERFORMANCE_MAX", "manual-cpc", 0, 0},
		{"DISPLAY", "manual-cpc", 0, 0},
		{"DEMAND_GEN", "target-roas", 0, 4},
		{"SEARCH", "target-cpa", 0, 0},
		{"SEARCH", "maximize-clicks", 5, 0},
		{"SEARCH", "target-roas", 0, 5000},
		{"SEARCH", "", 0, 0},
		{"SHOPPING", "manual-cpc", 0, 0},
	}
	for _, tc := range cases {
		if _, err := PlanBidStrategyChange(tc.channel, tc.strategy, tc.cpa, tc.roas); err == nil {
			t.Errorf("%s %s cpa=%v roas=%v: accepted, want refused", tc.channel, tc.strategy, tc.cpa, tc.roas)
		}
	}
}
