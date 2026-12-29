// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
)

// FieldCampaignBudget is the metaConfig field that puts the budget on the campaign (#1205): Advantage
// campaign budget, formerly Campaign Budget Optimization. Meta shares the one budget out across the
// campaign's ad sets.
//
// Meta's guide (https://developers.facebook.com/docs/marketing-api/bidding/guides/advantage-campaign-budget):
// the budget and the bid strategy go on the campaign and on none of its ad sets. What the strategy needs
// (bid_amount, bid_constraints) and the flight stay on each ad set.
const FieldCampaignBudget = "campaignBudget"

// CheckCampaignBudget refuses a campaign budget without an amount, and beside the options whose
// behaviour under one Meta does not document. Without CampaignBudget it refuses nothing.
func CheckCampaignBudget(in CampaignInput) error {
	switch {
	case !in.CampaignBudget:
		return nil
	case math.IsNaN(in.Budget) || in.Budget <= 0:
		return creativeOptionInvalid(FieldCampaignBudget, "needs budget, the campaign's whole budget, as a positive number")
	case in.AdSchedule != nil:
		return creativeOptionInvalid(FieldCampaignBudget, "cannot be combined with adSchedule")
	case in.FrequencyCap != nil:
		return creativeOptionInvalid(FieldCampaignBudget, "cannot be combined with frequencyCap")
	case in.SpendCap != nil:
		return creativeOptionInvalid(FieldCampaignBudget, "cannot be combined with spendCap; a lifetime budget already limits what the campaign spends")
	case in.ReconcileByName:
		return creativeOptionInvalid(FieldCampaignBudget, "cannot be combined with a create that may reuse a campaign by name")
	}
	return nil
}

// budgetPlans is what holds the create's budgets: the ad sets, or the campaign as one entry 0.
func budgetPlans(in CampaignInput, plans []adSetPlan) []adSetPlan {
	if in.CampaignBudget {
		return []adSetPlan{{budget: in.Budget}}
	}
	return plans
}

func budgetField(lifetime bool) string {
	if lifetime {
		return "lifetime_budget"
	}
	return "daily_budget"
}

// createBidStrategy is the bid_strategy of a create, sent on whichever level holds the budget.
func createBidStrategy(in CampaignInput) string {
	switch {
	case in.MinROAS != nil:
		return BidStrategyMinROAS
	case in.CostCap != nil:
		return BidStrategyCostCap
	case in.BidCap != 0:
		return BidStrategyBidCap
	}
	return "LOWEST_COST_WITHOUT_CAP"
}

// CampaignBudgetState is the budget a campaign holds, as Meta reports it, in the account currency's
// minor units. A nil amount is a budget the campaign does not hold.
type CampaignBudgetState struct {
	// AccountID is the account Meta reports the campaign under ("act_<digits>"), "" when it is not
	// readable. GET /{id} is not limited to one account, so the caller compares it.
	AccountID     string
	DailyMinor    *int64
	LifetimeMinor *int64
	// AmountUnparseable is a budget Meta reported that could not be read, which is not "no budget".
	AmountUnparseable bool
	// BidStrategy is the campaign's, which its ad sets share.
	BidStrategy string
}

// GetCampaignBudget reads the budget and bid strategy the campaign itself holds. It changes nothing.
func (c *Client) GetCampaignBudget(ctx context.Context, campaignID string) (*CampaignBudgetState, error) {
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, err
	}
	var resp struct {
		ID             string `json:"id"`
		AccountID      string `json:"account_id"`
		DailyBudget    string `json:"daily_budget"`
		LifetimeBudget string `json:"lifetime_budget"`
		BidStrategy    string `json:"bid_strategy"`
	}
	if err := c.doRequest(ctx, http.MethodGet, "/"+campaignID+"?fields=id,account_id,daily_budget,lifetime_budget,bid_strategy", nil, &resp); err != nil {
		return nil, fmt.Errorf("meta: read campaign %s budget: %w", campaignID, err)
	}
	if resp.ID != campaignID {
		return nil, fmt.Errorf("meta: read campaign %s budget: the response does not describe that campaign", campaignID)
	}
	out := &CampaignBudgetState{AccountID: canonicalAccountID(resp.AccountID), BidStrategy: strings.TrimSpace(resp.BidStrategy)}
	out.DailyMinor = parseMinorUnits(resp.DailyBudget, &out.AmountUnparseable)
	out.LifetimeMinor = parseMinorUnits(resp.LifetimeBudget, &out.AmountUnparseable)
	return out, nil
}

// UpdateCampaignBudget sets the budget the campaign holds. UpdateAdSetBudget's contract applies:
// budgetMinor comes from ResolveBudgetMinorUnits, lifetime must match what the campaign holds now, and
// the caller classifies the error with IsOutcomeUnconfirmed.
func (c *Client) UpdateCampaignBudget(ctx context.Context, campaignID string, budgetMinor int64, lifetime bool) error {
	if err := ValidateCampaignID(campaignID); err != nil {
		return err
	}
	if budgetMinor < 1 {
		return fmt.Errorf("meta: budget %d minor units is not a valid amount; it must come from ResolveBudgetMinorUnits", budgetMinor)
	}
	field := budgetField(lifetime)
	if err := c.doRequest(ctx, http.MethodPost, "/"+campaignID, map[string]any{field: strconv.FormatInt(budgetMinor, 10)}, nil); err != nil {
		return fmt.Errorf("meta: update campaign %s %s to %d: %w", campaignID, field, budgetMinor, err)
	}
	return nil
}
