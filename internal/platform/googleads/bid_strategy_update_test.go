// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"testing"
)

// TestPlanBidStrategyChange_MaskPerChannel pins the update mask and payload each strategy sends,
// including the standalone target_cpa on Display and Demand Gen (bidding.go's targetCPA).
func TestPlanBidStrategyChange_MaskPerChannel(t *testing.T) {
	cases := []struct {
		channel, strategy string
		cpa, roas         float64
		wantMask          string
	}{
		{"SEARCH", "manual-cpc", 0, 0, "manual_cpc.enhanced_cpc_enabled"},
		{"SEARCH", "maximize-clicks", 0, 0, "target_spend.cpc_bid_ceiling_micros"},
		{"SEARCH", "target-cpa", 10, 0, "maximize_conversions.target_cpa_micros"},
		{"SEARCH", "maximize-conversions", 0, 0, "maximize_conversions.target_cpa_micros"},
		{"DISPLAY", "target-cpa", 10, 0, "target_cpa.target_cpa_micros"},
		{"PERFORMANCE_MAX", "target-roas", 0, 4, "maximize_conversion_value.target_roas"},
	}
	for _, tc := range cases {
		plan, err := PlanBidStrategyChange(tc.channel, tc.strategy, tc.cpa, tc.roas, false)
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
		if _, err := PlanBidStrategyChange(tc.channel, tc.strategy, tc.cpa, tc.roas, false); err == nil {
			t.Errorf("%s %s cpa=%v roas=%v: accepted, want refused", tc.channel, tc.strategy, tc.cpa, tc.roas)
		}
	}
}

// bidRow is one bid strategy read row for campaign 555 with fields merged in (nil drops a field).
func bidRow(fields map[string]any) json.RawMessage {
	c := map[string]any{"resourceName": "customers/1234567890/campaigns/555", "id": "555", "status": "ENABLED",
		"advertisingChannelType": "SEARCH"}
	for k, v := range fields {
		if v == nil {
			delete(c, k)
			continue
		}
		c[k] = v
	}
	out, _ := json.Marshal(map[string]any{"campaign": c})
	return out
}

// TestGetCampaignBidStrategy_Mappings pins each Google strategy's caller name and target,
// including the portfolio clearing of Strategy.
func TestGetCampaignBidStrategy_Mappings(t *testing.T) {
	cases := []struct {
		name     string
		fields   map[string]any
		strategy string
		cpa      int64
		roas     float64
		folio    bool
	}{
		{"manual cpc", map[string]any{"biddingStrategyType": "MANUAL_CPC"}, "manual-cpc", 0, 0, false},
		{"target spend", map[string]any{"biddingStrategyType": "TARGET_SPEND"}, "maximize-clicks", 0, 0, false},
		{"maximize conversions", map[string]any{"biddingStrategyType": "MAXIMIZE_CONVERSIONS"}, "maximize-conversions", 0, 0, false},
		{"maximize conversions with target", map[string]any{"biddingStrategyType": "MAXIMIZE_CONVERSIONS",
			"maximizeConversions": map[string]any{"targetCpaMicros": "20000000"}}, "target-cpa", 20000000, 0, false},
		{"standalone target cpa", map[string]any{"biddingStrategyType": "TARGET_CPA",
			"targetCpa": map[string]any{"targetCpaMicros": "5000000"}}, "target-cpa", 5000000, 0, false},
		{"maximize conversion value", map[string]any{"biddingStrategyType": "MAXIMIZE_CONVERSION_VALUE"}, "maximize-conversion-value", 0, 0, false},
		{"maximize conversion value with target", map[string]any{"biddingStrategyType": "MAXIMIZE_CONVERSION_VALUE",
			"maximizeConversionValue": map[string]any{"targetRoas": 3.5}}, "target-roas", 0, 3.5, false},
		{"standalone target roas", map[string]any{"biddingStrategyType": "TARGET_ROAS",
			"targetRoas": map[string]any{"targetRoas": 2}}, "target-roas", 0, 2, false},
		{"unoffered strategy", map[string]any{"biddingStrategyType": "TARGET_IMPRESSION_SHARE"}, "", 0, 0, false},
		{"portfolio", map[string]any{"biddingStrategyType": "TARGET_SPEND",
			"biddingStrategy": "customers/1234567890/biddingStrategies/9"}, "", 0, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := settingsServer(t, []json.RawMessage{bidRow(tc.fields)})
			st, err := newAccountsTestClient(t, srv).GetCampaignBidStrategy(context.Background(), "555")
			if err != nil {
				t.Fatalf("GetCampaignBidStrategy: %v", err)
			}
			if st.Strategy != tc.strategy || st.TargetCPAMicros != tc.cpa || st.TargetROAS != tc.roas || st.Portfolio != tc.folio {
				t.Fatalf("got %+v, want strategy %q cpa %d roas %v portfolio %v", st, tc.strategy, tc.cpa, tc.roas, tc.folio)
			}
		})
	}
}

// TestGetCampaignBidStrategy_RefusesUntrustedRows pins every guard that keeps another
// campaign's, or an unreadable, bidding out of the read.
func TestGetCampaignBidStrategy_RefusesUntrustedRows(t *testing.T) {
	manual := map[string]any{"biddingStrategyType": "MANUAL_CPC"}
	cases := []struct {
		name string
		rows []json.RawMessage
	}{
		{"another campaign id", []json.RawMessage{bidRow(map[string]any{"biddingStrategyType": "MANUAL_CPC", "id": "556"})}},
		{"another resource name", []json.RawMessage{bidRow(map[string]any{"biddingStrategyType": "MANUAL_CPC",
			"resourceName": "customers/1234567890/campaigns/556"})}},
		{"no identity", []json.RawMessage{bidRow(map[string]any{"biddingStrategyType": "MANUAL_CPC", "id": nil, "resourceName": nil})}},
		{"two rows", []json.RawMessage{bidRow(manual), bidRow(manual)}},
		{"negative target cpa", []json.RawMessage{bidRow(map[string]any{"biddingStrategyType": "TARGET_CPA",
			"targetCpa": map[string]any{"targetCpaMicros": "-1"}})}},
		{"unreadable target cpa", []json.RawMessage{bidRow(map[string]any{"biddingStrategyType": "MAXIMIZE_CONVERSIONS",
			"maximizeConversions": map[string]any{"targetCpaMicros": "lots"}})}},
		{"negative target roas", []json.RawMessage{bidRow(map[string]any{"biddingStrategyType": "TARGET_ROAS",
			"targetRoas": map[string]any{"targetRoas": -2}})}},
		{"duplicate key", []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555","id":"555","biddingStrategyType":"MANUAL_CPC"}}`)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := settingsServer(t, tc.rows)
			if st, err := newAccountsTestClient(t, srv).GetCampaignBidStrategy(context.Background(), "555"); err == nil {
				t.Fatalf("got %+v, want refused", st)
			}
		})
	}
}

// TestGetCampaignBidStrategy_NoRowIsAbsent: Google holds no such campaign.
func TestGetCampaignBidStrategy_NoRowIsAbsent(t *testing.T) {
	srv, _, _ := settingsServer(t, nil)
	st, err := newAccountsTestClient(t, srv).GetCampaignBidStrategy(context.Background(), "555")
	if err != nil || st != nil {
		t.Fatalf("got %+v, %v; want nil, nil", st, err)
	}
}
