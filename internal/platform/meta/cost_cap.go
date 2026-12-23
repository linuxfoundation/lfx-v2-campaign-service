// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"math"
	"strconv"
	"strings"
)

// BidStrategyCostCap is the ad set bid_strategy of a cost cap (#1038): Meta sets every bid, aiming
// for an AVERAGE cost per result at or below bid_amount. It is not a maximum bid, so the bid lever,
// which writes a maximum cost per link click, refuses such an ad set (AdSetBid.CPCBidCap).
//
// Meta's bid strategy guide (https://developers.facebook.com/docs/marketing-api/bidding/overview/bid-strategy):
// billing_event must be IMPRESSIONS, pacing_type must be standard, and "optimization_goal must be
// compatible with cost cap". Its table lists the compatible objectives, and reach is not one of them.
const BidStrategyCostCap = "COST_CAP"

// CheckCostCap refuses a cost cap that cannot be valid whatever the account currency. The amount is
// in whole units of the ad ACCOUNT's currency, like the budget. Nil is no cap. Refused: an amount
// that is not finite and above zero, is over the bid ceiling, or is not below the budget (it could
// buy one result at most); beside a manual bid, the ad set's other bid strategy; on the awareness objective,
// which optimizes for reach; and with an ad schedule, whose day-parting is not standard pacing.
// A budget of zero or below is not compared: the create refuses that budget itself.
func CheckCostCap(costCap *float64, objective string, manualBid, scheduled bool, budget float64) error {
	if costCap == nil {
		return nil
	}
	v := *costCap
	switch {
	case math.IsNaN(v) || math.IsInf(v, 0) || v <= 0:
		return creativeOptionInvalid("costCap", "must be a positive amount in the ad account's currency")
	case v > metaMaxBid:
		return creativeOptionInvalid("costCap", "%s exceeds the largest amount this service sets (%s)", formatAmount(v), formatAmount(metaMaxBid))
	case manualBid:
		return creativeOptionInvalid("costCap", "cannot be combined with manual bidding; an ad set has one bid strategy, so remove one of the two")
	case defaultObjective(strings.ToLower(strings.TrimSpace(objective))) == "awareness":
		return creativeOptionInvalid("costCap", "is not available for the awareness objective, which optimizes for reach")
	case scheduled:
		return creativeOptionInvalid("costCap", "cannot be combined with adSchedule; Meta requires standard pacing for a cost cap")
	case budget > 0 && v >= budget:
		return creativeOptionInvalid("costCap", "%s is not below the budget %s, which could pay for one result at most", formatAmount(v), formatAmount(budget))
	}
	return nil
}

// costCapMinorUnits encodes a cost cap CheckCostCap accepted into the account currency's minor
// units, with the bid encoder: an amount finer than the currency's minor unit is refused, never
// rounded. Called before any write.
func costCapMinorUnits(costCap float64, offset int64) (int64, error) {
	minor, err := CreateBidMinorUnits(costCap, offset)
	if err != nil {
		if _, ok := BidAmountReason(err); !ok {
			return 0, err
		}
		return 0, creativeOptionInvalid("costCap", "%s is not a whole number of the ad account currency's minor units (1/%d); it is refused rather than rounded", formatAmount(costCap), offset)
	}
	return minor, nil
}

func formatAmount(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
