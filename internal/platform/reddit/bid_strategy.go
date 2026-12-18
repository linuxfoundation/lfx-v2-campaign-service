// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// ---------------------------------------------------------------------------
// Campaign bid strategies at create (#880)
//
// Every campaign this service creates uses campaign budget optimization (CBO). Reddit's Ads API v3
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

// campaignBidStrategyObjectives are the objectives a target cost or cost cap may be created on.
// video_views is left out: Reddit's spec says the VIDEO_VIEW_15S goal "requires a bid_type of
// CPV15" while this service sends a video campaign's bid type as CPM, so what a video target
// would be measured in is not settled.
var campaignBidStrategyObjectives = []string{"awareness", "traffic", "conversions"}

// CampaignBidStrategyObjectives returns the objectives ResolveCampaignBidStrategy accepts.
func CampaignBidStrategyObjectives() []string { return slices.Clone(campaignBidStrategyObjectives) }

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
	if !slices.Contains(campaignBidStrategyObjectives, objective) {
		return "", 0, fmt.Errorf("a target cost or cost cap is offered only with objective %s; objective %s is not one of them", strings.Join(campaignBidStrategyObjectives, ", "), domain.CallerValue(objective))
	}
	if math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 || amount > redditMaxBid {
		return "", 0, &bidAmountError{msg: "the target cost or cost cap must be a finite number greater than zero and at most " + formatBudgetAmount(redditMaxBid)}
	}
	micros := toMicrodollars(amount)
	if float64(micros)/1_000_000 != amount || micros < 1 {
		return "", 0, &bidAmountError{msg: "the target cost or cost cap " + formatBudgetAmount(amount) + " is not a whole number of micro-units; it is refused rather than rounded"}
	}
	return strategy, micros, nil
}
