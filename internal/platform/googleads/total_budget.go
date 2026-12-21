// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"fmt"
	"time"
)

// Campaign total budgets (G16): CampaignInput.LifetimeBudget makes Budget the total for the
// whole flight rather than an average daily amount. Google stores that as a campaign_budget with
// period CUSTOM_PERIOD and total_amount_micros instead of amount_micros ("Create budgets" in the
// Google Ads API guide). Google's rules, all checked here before the budget mutate:
//
//   - Search, Performance Max, Demand Gen, Standard Shopping and YouTube campaigns only ("About
//     campaign total budgets", Google Ads help 10486938). This client creates no Shopping
//     campaign, and its Video campaign is a Video ACTION campaign whose bidding (maximize
//     conversions) is not among the YouTube strategies that page lists, so Video is refused with
//     Display.
//   - A set start and end date. Without an end date Google refuses the campaign with
//     CampaignError.END_DATE_TIME_REQUIRED_FOR_TOTAL_BUDGET, after the budget exists.
//   - A flight of 3 to 90 days on Search and Performance Max, and up to one year on Demand Gen;
//     a longer one is CampaignError.DURATION_TOO_LONG_FOR_TOTAL_BUDGET.
//   - Never shared. Every budget this client creates is already explicitly_shared=false.
//
// The budget type cannot be changed after the campaign is created, and the live-edit path
// (UpdateCampaignBudget) changes only the amount, so a total budget stays a total budget.
const (
	minTotalBudgetDays          = 3
	maxTotalBudgetDays          = 90
	maxTotalBudgetDaysDemandGen = 365
)

// validateTotalBudget refuses a total budget the create cannot send. With lifetime false it
// returns nil and checks nothing, so a daily create is unchanged. The dates are the caller's
// YYYY-MM-DD flight window, already format-checked by validateFlightWindow.
func validateTotalBudget(kind string, lifetime bool, startDate, endDate string) error {
	if !lifetime {
		return nil
	}
	maxDays := maxTotalBudgetDays
	switch kind {
	case campaignKindSearch, campaignKindPerformanceMax:
	case campaignKindDemandGen:
		maxDays = maxTotalBudgetDaysDemandGen
	default:
		return fmt.Errorf("google-ads: lifetimeBudget is not supported on %s (Google offers campaign total budgets on Search, Performance Max and Demand Gen here); use a daily budget", kind)
	}
	if startDate == "" || endDate == "" {
		return fmt.Errorf("google-ads: lifetimeBudget needs both startDate and endDate (Google requires a set flight for a campaign total budget)")
	}
	start, err := time.Parse(campaignDateOnlyLayout, startDate)
	if err != nil {
		return fmt.Errorf("google-ads: lifetimeBudget start date %q is not a valid YYYY-MM-DD date", startDate)
	}
	end, err := time.Parse(campaignDateOnlyLayout, endDate)
	if err != nil {
		return fmt.Errorf("google-ads: lifetimeBudget end date %q is not a valid YYYY-MM-DD date", endDate)
	}
	// Both days count: the campaign starts at 00:00:00 on startDate and ends at 23:59:59 on
	// endDate (validateFlightWindow).
	days := int(end.Sub(start).Hours()/24) + 1
	if days < minTotalBudgetDays || days > maxDays {
		return fmt.Errorf("google-ads: lifetimeBudget needs a flight of %d to %d days on %s; %s to %s is %d", minTotalBudgetDays, maxDays, kind, startDate, endDate, days)
	}
	return nil
}

// withTotal returns b as a campaign total budget when lifetime is true: the amount moves from
// amount_micros to total_amount_micros and the period is CUSTOM_PERIOD. The two amount fields are
// mutually exclusive upstream. With lifetime false b is returned unchanged, so the daily request
// body is byte for byte what it was before G16.
func (b campaignBudgetCreate) withTotal(lifetime bool) campaignBudgetCreate {
	if !lifetime {
		return b
	}
	total := b.AmountMicros
	b.TotalAmountMicros = &total
	b.AmountMicros = 0
	b.Period = budgetPeriodCustom
	return b
}

// budgetAmountLabel describes the budget for a step line: "50.00/day" for a daily budget and
// "500.00 total for the flight" for a total one, both in the account currency.
func budgetAmountLabel(budget float64, lifetime bool) string {
	if lifetime {
		return fmt.Sprintf("%.2f total for the flight", budget)
	}
	return fmt.Sprintf("%.2f/day", budget)
}

// reuseBudgetForCreate is the DUPLICATE_NAME arm's reuse for a create that may ask for a total
// budget. A daily create goes to reuseBudgetAfterDuplicateName unchanged. A total-budget create
// never reuses: that path adopts only a DAILY budget and aligns its daily amount, so adopting one
// for a total-budget create would set the whole-flight total as a DAILY amount and spend it every
// day. The refusal leaves the existing budget for an operator to remove in Google Ads, as a
// CUSTOM_PERIOD orphan already is.
func (c *Client) reuseBudgetForCreate(ctx context.Context, budgetName string, amountMicros int64, budget float64, lifetime bool) (resourceName, budgetID string, steps []string, err error) {
	if lifetime {
		return "", "", nil, fmt.Errorf("google-ads campaign budget %q already exists and this create asks for a total budget, which never reuses an existing budget; remove that budget in Google Ads, then retry", budgetName)
	}
	return c.reuseBudgetAfterDuplicateName(ctx, budgetName, amountMicros, budget)
}

// budgetFromTotalCreateResponse is budgetFromCreateResponse for a create that may ask for a total
// budget. A daily create goes there unchanged. A total-budget create whose 2xx names no budget is
// refused rather than recovered: recoverBudgetAfterUnreadableCreate accepts only a DAILY budget
// whose amount_micros equals the amount passed in, which for a total create is the whole-flight
// total, so a stale same-named daily budget at that amount would be attached and spend the total
// every day. The new budget stays in the account for an operator to find, as on the reuse refusal.
func (c *Client) budgetFromTotalCreateResponse(ctx context.Context, channel, budgetName string, amountMicros int64, body []byte, lifetime bool) (resourceName, budgetID, recoveryStep string, err error) {
	if !lifetime {
		return c.budgetFromCreateResponse(ctx, channel, budgetName, amountMicros, body)
	}
	resourceName, budgetID, parseErr := firstResourceName(body)
	if parseErr != nil {
		return "", "", "", fmt.Errorf("google-ads %s budget %q WAS created (campaignBudgets:mutate answered success) but its response carried no usable resource name, and a total budget is never recovered by lookup, so the campaign was never attempted; find it by name in Google Ads change history before retrying: %w", channel, budgetName, parseErr)
	}
	return resourceName, budgetID, "", nil
}
