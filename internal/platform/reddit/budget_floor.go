// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"fmt"
	"math"
	"time"
)

// DAILY SPEND FLOOR (#703).
//
// Reddit refuses a campaign whose budget works out below its $5 daily minimum, with a bare 400
// on the campaign POST. Prod, 1 Dec 2026: $100 lifetime over a 283-day flight (about $0.35 a day)
// was refused; the same create with $150 over 30 days ($5 a day) was accepted. Reddit's
// advertiser guidance states the $5 daily minimum; no separate lifetime minimum is enforced here,
// because none is confirmed.
//
// HOW THE FLIGHT IS MEASURED. Exactly as the campaign carries it: from the effective start_time
// (00:00 UTC of the start date, or now+redditPastStartBuffer once that has passed) to end_time,
// which is 00:00 UTC of the end date, so the end date itself is not a day of the flight. The
// length is fractional days, not a calendar-day count: a start nudged into today shortens the
// flight and so RAISES the per-day rate, and rounding it up to a whole day would refuse a
// budget Reddit accepts (the accepted 1 Dec create started at 23:33 UTC on its first day).
//
// A daily budget (goal_type DAILY_SPEND) is the per-day amount itself, so it is held to $5
// directly. Non-finite, non-positive and malformed inputs are left to CreateCampaign's own
// refusals, which own those sentences.

// MinDailySpendUSD is Reddit's minimum spend per day, in the account currency (USD).
const MinDailySpendUSD = 5.0

// budgetFloorEpsilon absorbs float error, so a budget of exactly $5 × days is accepted.
const budgetFloorEpsilon = 1e-9

// ValidateBudgetFloor refuses a budget below Reddit's daily minimum for a campaign running from
// start to end (the start_time and end_time the campaign carries). goalType is the campaign's
// goal_type (GoalTypeLifetimeSpend or GoalTypeDailySpend); any other value is not checked.
// The error is a plain sentence; callers wrap it as their refusal.
func ValidateBudgetFloor(budgetUSD float64, goalType string, start, end time.Time) error {
	if math.IsNaN(budgetUSD) || math.IsInf(budgetUSD, 0) || budgetUSD <= 0 {
		return nil
	}
	switch goalType {
	case GoalTypeDailySpend:
		if budgetUSD+budgetFloorEpsilon < MinDailySpendUSD {
			return fmt.Errorf("daily budget $%.2f is below Reddit's minimum of $%.0f a day; raise the daily budget to at least $%.0f", budgetUSD, MinDailySpendUSD, MinDailySpendUSD)
		}
		return nil
	case GoalTypeLifetimeSpend:
		if !end.After(start) {
			return nil
		}
		days := end.Sub(start).Hours() / 24
		floor := MinDailySpendUSD * days
		if budgetUSD+budgetFloorEpsilon >= floor {
			return nil
		}
		minTotal := math.Ceil(floor*100-budgetFloorEpsilon) / 100
		return fmt.Errorf("lifetime budget $%.2f over a %.1f-day flight (%s to %s, UTC) is $%.2f a day, below Reddit's minimum of $%.0f a day; raise the budget to at least $%.2f or shorten the flight",
			budgetUSD, days, start.UTC().Format("2006-01-02"), end.UTC().Format("2006-01-02"), budgetUSD/days, MinDailySpendUSD, minTotal)
	default:
		return nil
	}
}

// ValidateBudgetFloorDates is ValidateBudgetFloor for a create request's YYYY-MM-DD dates and
// budgetType, for a caller (the dispatch preflight) that checks before any client exists. It
// derives the flight the way CreateCampaign sends it: start_time is 00:00 UTC of the start date,
// nudged to now+redditPastStartBuffer when that is earlier, and end_time is 00:00 UTC of the end
// date. The nudged start is truncated to the whole second, as toRedditTimestamp sends it, so the
// job's own start (taken later, truncated the same way) is never earlier than this one: the flight
// it measures is never longer, and a budget admitted here is never refused there. Dates that do not parse, an end not after the effective start, and a budgetType
// ResolveBudgetGoalType refuses are left to CreateCampaign and checkRedditBudgetType.
func ValidateBudgetFloorDates(budgetUSD float64, budgetType, startDate, endDate string, now time.Time) error {
	goalType, err := ResolveBudgetGoalType(budgetType)
	if err != nil {
		return nil
	}
	start, err := time.ParseInLocation("2006-01-02", startDate, time.UTC)
	if err != nil {
		return nil
	}
	end, err := time.ParseInLocation("2006-01-02", endDate, time.UTC)
	if err != nil {
		return nil
	}
	if horizon := now.UTC().Add(redditPastStartBuffer).Truncate(time.Second); start.Before(horizon) {
		start = horizon
	}
	return ValidateBudgetFloor(budgetUSD, goalType, start, end)
}
