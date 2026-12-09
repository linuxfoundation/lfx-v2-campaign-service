// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// Budget pacings a ReusedCampaign reports, in the vocabulary campaign rows record (budget_type).
const (
	reusedBudgetLifetime = "lifetime"
	reusedBudgetDaily    = "daily"
)

// ReusedCampaign is what LinkedIn reported about a campaign CreateCampaign found by name in the
// campaign group and reused instead of creating one (#722). A reused campaign keeps its own bid,
// budget and settings, so these, not the request's, describe what it runs with. Each field is
// empty when the search result did not carry it.
type ReusedCampaign struct {
	// Status is the campaign's LinkedIn status when it was found, lower-cased: active, paused,
	// draft, and so on. Never archived or deleted, which the lookup skips.
	Status string `json:"status,omitempty"`
	// BudgetAmount is its budget in whole USD units with BudgetType its pacing: lifetime when the
	// campaign has a totalBudget (a capped lifetime campaign also has a daily cap), else daily.
	// Both empty when LinkedIn reported no budget, an unreadable amount, or a currency other than
	// USD, which every campaign this service creates budgets in.
	BudgetAmount float64 `json:"budgetAmount,omitempty"`
	BudgetType   string  `json:"budgetType,omitempty"`
	// CreatedAt is when LinkedIn created the campaign (changeAuditStamps.created), RFC 3339 in UTC.
	CreatedAt string `json:"createdAt,omitempty"`
}

// reusedCampaignFrom reads a ReusedCampaign off the campaign search result findCampaignInGroup
// matched. Never nil, so a found campaign is always reported as reused, however little the search
// result said about it.
func reusedCampaignFrom(el responseElement) *ReusedCampaign {
	r := &ReusedCampaign{Status: strings.ToLower(strings.TrimSpace(el.Status))}
	budget, pacing := el.TotalBudget, reusedBudgetLifetime
	if budget == nil {
		budget, pacing = el.DailyBudget, reusedBudgetDaily
	}
	if budget != nil && strings.EqualFold(strings.TrimSpace(budget.CurrencyCode), "USD") {
		if amount, err := strconv.ParseFloat(strings.TrimSpace(budget.Amount), 64); err == nil && amount > 0 && !math.IsInf(amount, 0) {
			r.BudgetAmount, r.BudgetType = amount, pacing
		}
	}
	if el.ChangeAuditStamps != nil && el.ChangeAuditStamps.Created.Time > 0 {
		r.CreatedAt = time.UnixMilli(el.ChangeAuditStamps.Created.Time).UTC().Format(time.RFC3339)
	}
	return r
}
