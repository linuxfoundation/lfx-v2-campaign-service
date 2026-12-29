// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"math"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// Value bidding (#1187): a conversions ad set that aims for the highest total purchase value, with an
// optional floor on the return on ad spend (ROAS). Meta's pages, read 2026-12-29:
//
//   - Ad Set (https://developers.facebook.com/docs/marketing-api/reference/ad-campaign): "VALUE:
//     Optimize for maximum total purchase value within the specified attribution window."
//   - Bid strategy (https://developers.facebook.com/docs/marketing-api/bidding/overview/bid-strategy):
//     a minimum ROAS needs optimization_goal VALUE and bid_constraints.roas_average_floor, the floor
//     "scaled up 10000x" within [100, 10000000], and no bid_amount. Its example promotes a pixel's
//     PURCHASE event. The ad account must have access to value optimization.
//
// Neither page says that VALUE takes a cost cap or a custom conversion, so both are refused here. Nor do
// they say whether a minimum ROAS takes an ad schedule, which is left to Meta. Not verified against a
// live ad account.
const (
	OptimizationOffsiteConversions = "OFFSITE_CONVERSIONS"
	OptimizationValue              = "VALUE"

	// BidStrategyMinROAS is the ad set bid_strategy of a minimum ROAS. The bid lever refuses such an ad
	// set (AdSetBid.CPCBidCap).
	BidStrategyMinROAS = "LOWEST_COST_WITH_MIN_ROAS"

	minROASScale     = 10000
	lowestROASFloor  = 100
	highestROASFloor = 10_000_000
)

// IsValueGoal reports whether goal is VALUE, which has its own deployment flag.
func IsValueGoal(goal string) bool {
	return strings.ToUpper(strings.TrimSpace(goal)) == OptimizationValue
}

// CheckValueGoal refuses a VALUE goal that does not count a pixel's purchases. Any other goal passes.
func CheckValueGoal(goal, conversionEvent, customConversionID string) error {
	if !IsValueGoal(goal) {
		return nil
	}
	if strings.TrimSpace(customConversionID) != "" {
		return creativeOptionInvalid("optimizationGoal", "VALUE needs the purchase values a pixel reports and cannot be used with customConversionId; send pixelId instead")
	}
	if e := strings.ToUpper(strings.TrimSpace(conversionEvent)); e != "" && e != DefaultConversionEvent {
		return creativeOptionInvalid("optimizationGoal", "VALUE needs the %s conversion event, not %s; omit conversionEvent", DefaultConversionEvent, domain.CallerValue(e))
	}
	return nil
}

// CheckMinROAS refuses a minimum ROAS without the VALUE goal, or one Meta cannot take: it is a ratio
// (2 is two units of purchase value for each unit spent) from 0.01 to 1000 in steps of 0.0001. Nil is no
// minimum. VALUE already refuses a cost cap (CheckGoalDelivery) and a manual bid (ManualBidSupported).
//
// It returns the roas_average_floor to send, 0 for no minimum. A minimum finer than Meta's step is refused,
// never rounded: the check reads the shortest decimal that is the same number, which is what was sent.
func CheckMinROAS(minROAS *float64, goal string) (int64, error) {
	if minROAS == nil {
		return 0, nil
	}
	if !IsValueGoal(goal) {
		return 0, creativeOptionInvalid("minRoas", "needs optimizationGoal VALUE, which aims for purchase value; send it, or omit minRoas")
	}
	v := *minROAS
	if math.IsNaN(v) || v < float64(lowestROASFloor)/minROASScale || v > highestROASFloor/minROASScale {
		return 0, creativeOptionInvalid("minRoas", "must be a ratio from 0.01 to 1000 (2 is two units of purchase value for each unit spent)")
	}
	if _, frac, _ := strings.Cut(formatAmount(v), "."); len(frac) > 4 {
		return 0, creativeOptionInvalid("minRoas", "%s has more than four decimal places, the finest Meta takes; it is refused rather than rounded", formatAmount(v))
	}
	return int64(math.Round(v * minROASScale)), nil
}
