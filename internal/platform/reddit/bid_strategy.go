// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"fmt"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// ---------------------------------------------------------------------------
// Campaign bid strategies at create (#880)
//
// A target cost or cost cap needs campaign budget optimization (CBO), which every create uses unless
// it sets AdGroupBudgets. Reddit's Ads API v3
// OpenAPI document (components_schema_campaign_create_manual) puts bidding on the CAMPAIGN under
// CBO: the campaign's bid_strategy is "Required when is_campaign_budget_optimization is true" and is
// one of BIDLESS, MAXIMIZE_VOLUME or TARGET_CPX; its bid_value is "Used when
// is_campaign_budget_optimization is true" and "If set at campaign level, it can't be set at ad
// group level"; and an ad group's bid_strategy and bid_type must match the campaign's for a CBO
// campaign (components_schema_ad_group_manual). So a target cost or a cost cap is sent as the
// campaign's bid_strategy and bid_value, every ad group (split ones included) repeats the strategy
// and the bid type, and no ad group sends a bid_value.
//
// The enum descriptions are the strategies' meaning: TARGET_CPX "Optimize toward a target cost per
// action. Set bid_value to the target cost in microcurrency"; MAXIMIZE_VOLUME "Maximize result
// volume. Use bid_value as the cost cap in microcurrency".
//
// MANUAL_BIDDING is not in the campaign's enum, so a manual CPM bid has no documented CBO shape and
// is not offered here; the bid type stays the objective's (redditObjectiveParams).
//
// The spec names no objective for either strategy. Reddit refused a target cost on a traffic
// campaign (paused prod create, 2026-12-29, #1192): "Target Cost is not supported for campaign
// budget optimized campaigns with this objective. Use Lowest Cost or Cost Cap instead." The same day
// it refused a cost cap on a conversions campaign (#1196): "Cost Cap is not supported for campaign
// budget optimized campaigns with this objective. Use Lowest Cost or Target Cost instead." It
// accepted a target cost on conversions and a cost cap on traffic. No live create has sent either on
// awareness.
// ---------------------------------------------------------------------------

// The campaign bid strategies a create may choose beyond the default BIDLESS.
const (
	// BidStrategyTargetCost is Reddit's TARGET_CPX: bid_value is the target cost per result.
	BidStrategyTargetCost = "TARGET_CPX"
	// BidStrategyCostCap is Reddit's MAXIMIZE_VOLUME: bid_value is the cost cap per result.
	BidStrategyCostCap = "MAXIMIZE_VOLUME"
)

// campaignBidStrategies are the accepted CampaignInput.BidStrategy values, in a fixed order.
var campaignBidStrategies = []string{BidStrategyTargetCost, BidStrategyCostCap}

// CampaignBidStrategies returns the accepted CampaignInput.BidStrategy values, in a fixed order.
func CampaignBidStrategies() []string { return slices.Clone(campaignBidStrategies) }

// campaignBidStrategyObjectives are the objectives each strategy may be created on. Reddit does not
// support a target cost on traffic (#1192) or a cost cap on conversions (#1196).
// video_views is left out: a VIDEO_VIEW_15S campaign bids CPV15 (#882) and a VIDEO_VIEW_6S one CPM,
// and no live create has sent a target cost on either, so what a video target is measured in is
// not settled.
var campaignBidStrategyObjectives = map[string][]string{
	BidStrategyTargetCost: {"awareness", "conversions"},
	BidStrategyCostCap:    {"awareness", "traffic"},
}

// ResolveCampaignBidStrategy validates a campaign bid strategy and its amount against the objective
// the campaign would be created with (resolved like CreateCampaign: empty is the default,
// conversions) and returns the strategy and the bid_value in micro-units. The amount is in the ad
// account's currency, major units, like BudgetUSD: finite, above zero, at most 1,000,000 and a
// whole number of micro-units (refused, never rounded). Its errors are service-authored sentences;
// a caller value appears only through domain.CallerValue.
func ResolveCampaignBidStrategy(objective, strategy string, amount float64) (string, int64, error) {
	if !slices.Contains(campaignBidStrategies, strategy) {
		return "", 0, fmt.Errorf("bid strategy %s is not one of %s", domain.CallerValue(strategy), strings.Join(campaignBidStrategies, ", "))
	}
	if objective == "" {
		objective = defaultRedditObjective
	}
	if _, known := redditObjectiveParams[objective]; !known {
		return "", 0, fmt.Errorf("unsupported Reddit objective: %s", domain.CallerValue(objective))
	}
	if strategy == BidStrategyTargetCost && objective == "traffic" { // #1192
		return "", 0, fmt.Errorf("reddit does not support a target cost with objective traffic; use a cost cap or automatic bidding")
	}
	if strategy == BidStrategyCostCap && objective == "conversions" { // #1196
		return "", 0, fmt.Errorf("reddit does not support a cost cap with objective conversions; use a target cost or automatic bidding")
	}
	if allowed := campaignBidStrategyObjectives[strategy]; !slices.Contains(allowed, objective) {
		what := "a target cost"
		if strategy == BidStrategyCostCap {
			what = "a cost cap"
		}
		return "", 0, fmt.Errorf("%s is offered only with objective %s; objective %s is not one of them", what, strings.Join(allowed, ", "), domain.CallerValue(objective))
	}
	micros, err := bidAmountMicros("the target cost or cost cap", amount)
	if err != nil {
		return "", 0, err
	}
	return strategy, micros, nil
}
