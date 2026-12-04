// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// TestCampaignResult_ReportsBudgetAsAPair pins #712: the recorded budget reaches the campaign
// resource and its index document as a pair, and a row missing either half leaves both absent
// (never 0, never a pacing with no amount).
func TestCampaignResult_ReportsBudgetAsAPair(t *testing.T) {
	amount, daily, lifetime := 75.5, model.BudgetDaily, model.BudgetLifetime
	cases := []struct {
		name       string
		amount     *float64
		budgetType *model.BudgetType
		wantAmount *float64
		wantType   string
	}{
		{"daily budget", &amount, &daily, &amount, "daily"},
		{"lifetime budget", &amount, &lifetime, &amount, "lifetime"},
		{"nothing recorded", nil, nil, nil, ""},
		{"amount without pacing", &amount, nil, nil, ""},
		{"pacing without amount", nil, &daily, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := campaignResult(&model.Campaign{ID: "c1", BudgetAmount: tc.amount, BudgetType: tc.budgetType})
			if tc.wantAmount == nil {
				if got.BudgetAmount != nil || got.BudgetType != nil {
					t.Fatalf("budget = %v / %v, want both absent", got.BudgetAmount, got.BudgetType)
				}
				return
			}
			if got.BudgetAmount == nil || *got.BudgetAmount != *tc.wantAmount || got.BudgetType == nil || *got.BudgetType != tc.wantType {
				t.Fatalf("budget = %v / %v, want %v / %s", got.BudgetAmount, got.BudgetType, *tc.wantAmount, tc.wantType)
			}
		})
	}
}

// TestCampaignDoc_IndexesBudget: the index document carries the budget exactly as the API returns
// it, in snake_case, and omits both fields (no "null") when none is recorded.
func TestCampaignDoc_IndexesBudget(t *testing.T) {
	amount, daily := 75.5, model.BudgetDaily
	raw, err := json.Marshal(campaignDoc(campaignResult(&model.Campaign{ID: "c1", BudgetAmount: &amount, BudgetType: &daily})))
	if err != nil {
		t.Fatalf("marshal campaign doc: %v", err)
	}
	for _, want := range []string{`"budget_amount":75.5`, `"budget_type":"daily"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("campaign doc missing %s\ngot: %s", want, raw)
		}
	}

	raw, err = json.Marshal(campaignDoc(campaignResult(&model.Campaign{ID: "c2"})))
	if err != nil {
		t.Fatalf("marshal campaign doc: %v", err)
	}
	for _, absent := range []string{`"budget_amount"`, `"budget_type"`, "null"} {
		if strings.Contains(string(raw), absent) {
			t.Errorf("an unrecorded budget must omit %s\ngot: %s", absent, raw)
		}
	}
}
