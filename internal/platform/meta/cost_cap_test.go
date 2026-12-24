// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func costCapOf(v float64) *float64 { return &v }

// TestCreateCampaign_CostCapReachesTheAdSet: the ad set is COST_CAP with bid_amount in the account
// currency's minor units, still billed on impressions, and the bid lever does not read it as a max CPC.
func TestCreateCampaign_CostCapReachesTheAdSet(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset int64
		capAmt float64
		want   float64
	}{
		{"cents", 100, 12.5, 1250},
		{"zero-decimal currency", 1, 12, 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adsetCap := newBodyCapture()
			srv := metaFieldServer(t, adsetCap, newBodyCapture())
			defer srv.Close()
			in := metaFieldInput()
			in.CostCap = costCapOf(tc.capAmt)
			if _, err := biddingClient(srv.URL, tc.offset).CreateCampaign(context.Background(), in); err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			body := adsetCap.get()
			if body["bid_strategy"] != "COST_CAP" || body["billing_event"] != "IMPRESSIONS" || body["bid_amount"] != tc.want {
				t.Fatalf("bid_strategy=%v billing_event=%v bid_amount=%v, want COST_CAP, IMPRESSIONS, %v",
					body["bid_strategy"], body["billing_event"], body["bid_amount"], tc.want)
			}
			if _, has := body["pacing_type"]; has {
				t.Fatalf("pacing_type = %v, want none (standard)", body["pacing_type"])
			}
			got := AdSetBid{BidStrategy: "COST_CAP", BillingEvent: "IMPRESSIONS", OptimizationGoal: body["optimization_goal"].(string)}
			if got.CPCBidCap() {
				t.Fatal("a cost cap must not read as a link-click bid cap")
			}
		})
	}
}

// TestCheckCostCap covers every rule that needs no account currency.
func TestCheckCostCap(t *testing.T) {
	cases := []struct {
		name      string
		costCap   *float64
		objective string
		manual    bool
		scheduled bool
		budget    float64
		want      string
	}{
		{name: "absent beside everything", objective: "awareness", manual: true, scheduled: true},
		{name: "traffic", costCap: costCapOf(5), objective: "traffic", budget: 100},
		{name: "no objective is traffic", costCap: costCapOf(5), budget: 100},
		{name: "just below the budget", costCap: costCapOf(99.99), objective: "conversions", budget: 100},
		{name: "unread budget is not compared", costCap: costCapOf(5), objective: "leads"},
		{name: "zero", costCap: costCapOf(0), budget: 100, want: "must be a positive amount"},
		{name: "negative", costCap: costCapOf(-1), budget: 100, want: "must be a positive amount"},
		{name: "NaN", costCap: costCapOf(math.NaN()), budget: 100, want: "must be a positive amount"},
		{name: "over the ceiling", costCap: costCapOf(1_000_001), budget: 9_000_000, want: "exceeds the largest amount"},
		{name: "manual bid", costCap: costCapOf(5), manual: true, budget: 100, want: "manual bidding"},
		{name: "awareness", costCap: costCapOf(5), objective: " Awareness ", budget: 100, want: "awareness objective"},
		{name: "ad schedule", costCap: costCapOf(5), scheduled: true, budget: 100, want: "adSchedule"},
		{name: "equal to the budget", costCap: costCapOf(100), budget: 100, want: "not below the budget 100"},
		{name: "above the budget", costCap: costCapOf(100.01), budget: 100, want: "not below the budget 100"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckCostCap(tc.costCap, tc.objective, tc.manual, tc.scheduled, tc.budget)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), "metaConfig.costCap") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want an ErrCreateConfigInvalid for metaConfig.costCap naming %q", err, tc.want)
			}
		})
	}
}

// TestCreateCampaign_CostCapRefusalsCreateNothing: the client runs the same rules itself, and an
// amount finer than the currency's minor unit is refused after the account read, never rounded.
func TestCreateCampaign_CostCapRefusalsCreateNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset int64
		capAmt float64
		bidCap float64
		want   string
	}{
		{"fractional yen", 1, 1.5, 0, "refused rather than rounded"},
		{"beside a bid cap", 100, 5, 1, "manual bidding"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("no write may be sent, got %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"name":"LF Core","account_status":1}`))
			}))
			defer srv.Close()
			in := metaFieldInput()
			in.CostCap, in.BidCap = costCapOf(tc.capAmt), tc.bidCap
			res, err := biddingClient(srv.URL, tc.offset).CreateCampaign(context.Background(), in)
			if res != nil || !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("result = %+v, err = %v; want nil and a refusal naming %q", res, err, tc.want)
			}
		})
	}
}
