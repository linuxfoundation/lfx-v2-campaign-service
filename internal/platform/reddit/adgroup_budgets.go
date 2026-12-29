// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// PER-AD-GROUP BUDGETS (campaign budget optimization OFF) AND THE CAMPAIGN SPEND CAP (#902).
//
// Every create used to turn campaign budget optimization (CBO) on: the campaign carried
// is_campaign_budget_optimization true, goal_type and goal_value, and the ad groups no budget.
// CampaignInput.AdGroupBudgets turns it off: the campaign is created with
// is_campaign_budget_optimization false and none of cboOnlyCampaignFields, and each ad group
// carries its own goal_type (the create's pacing) and goal_value (micro-units,
// encoded like the campaign budget). A split create (#804) budgets its Communities and Keywords
// ad groups separately; a single ad group takes AdGroup.
//
// What CBO off cannot carry, refused before any upstream call (CheckAdGroupBudgetsCompatible):
//   - an attribution window (#854): Reddit documents the campaign's view_through_conversion_type as
//     needing CBO. The caller's choice is refused; the objective's default goes on each ad group;
//   - dayparting (#549 gap 13): Reddit documents the campaign schedule only under CBO;
//   - a target cost or cost cap (#880): the spec defines the campaign's bid_strategy and bid_value
//     only under CBO.
// A manual bid needs CBO off (#881): it is an ad-group bid (MANUAL_BIDDING and bid_value on each ad
// group), and the bid lever already accepts a CBO-off campaign with no campaign strategy.
//
// The budget lever (PATCH .../budget) keeps refusing a CBO-off campaign with 409
// (domain.ErrBudgetUnwritable): it will not choose how to split an amount across ad groups.
//
// CampaignInput.SpendCap is the campaign's spend_cap in micro-units. Reddit's v3 spec (2026-12-29)
// names the field, "Available for non-CBO campaigns and when goal_type is DAILY_SPEND for CBO
// campaigns", so CheckSpendCapBudget refuses a cap with a lifetime budget under CBO (#1176).
// Reddit accepted a cap of 500 on a paused CBO campaign with a daily budget of 10 (2026-12-29); a
// cap without CBO is not verified live. The dispatcher keeps it behind REDDIT_SPEND_CAP_ENABLED.

// cboOnlyCampaignFields are the campaign fields left out when campaign budget optimization is off.
// Reddit's v3 spec (2026-12-29) describes goal_type, goal_value, bid_strategy, bid_type and
// start_time as used only under CBO; end_time and optimization_goal go with them, because the ad
// groups carry the flight and the goal (#1173). The pixel and view_through_conversion_type, which
// the spec limits the same way, are withheld where CreateCampaign adds them.
var cboOnlyCampaignFields = []string{
	"goal_type", "goal_value", "bid_strategy", "bid_type", "start_time", "end_time", "optimization_goal",
}

const (
	// FieldAdGroupBudgets and FieldSpendCap are the redditConfig keys a refusal names.
	FieldAdGroupBudgets = "adGroupBudgets"
	FieldSpendCap       = "spendCap"

	// AdGroupBudgetKeyCommunities, AdGroupBudgetKeyKeywords and AdGroupBudgetKeyAdGroup are the
	// adGroupBudgets keys: the two ad groups of a split create, or the one ad group otherwise.
	AdGroupBudgetKeyCommunities = "communities"
	AdGroupBudgetKeyKeywords    = "keywords"
	AdGroupBudgetKeyAdGroup     = "adGroup"
)

// AdGroupBudgets are the per-ad-group budgets of a CBO-off create, in the ad account's currency
// (major units, like BudgetUSD). A split create (subreddits AND keywords) sets Communities and
// Keywords; any other create sets AdGroup. Unset amounts are zero.
type AdGroupBudgets struct {
	Communities float64 `json:"communities,omitempty"`
	Keywords    float64 `json:"keywords,omitempty"`
	AdGroup     float64 `json:"adGroup,omitempty"`
}

// adGroupBudgetPlan is a resolved AdGroupBudgets: the goal_value of each ad group the create
// makes, in micro-units.
type adGroupBudgetPlan struct {
	communities, keywords, single int64
}

// forTargeting returns the goal_value of the ad group with this split role ("" for the single
// ad group of an unsplit create).
func (p adGroupBudgetPlan) forTargeting(targeting string) int64 {
	switch targeting {
	case AdGroupTargetingCommunities:
		return p.communities
	case AdGroupTargetingKeywords:
		return p.keywords
	default:
		return p.single
	}
}

// SplitsAdGroups reports whether a create with these subreddits and keywords makes two ad groups
// (#804), decided exactly as CreateCampaign decides it.
func SplitsAdGroups(subreddits, keywords []string) bool {
	return len(NormalizeSubreddits(subreddits)) > 0 && len(keywords) > 0
}

// CheckAdGroupBudgetsCompatible refuses the create choices Reddit documents only under campaign
// budget optimization, which per-ad-group budgets turn off. The error is a plain sentence.
func CheckAdGroupBudgetsCompatible(attributionWindow string, scheduleWindows int, bidStrategy string) error {
	switch {
	case attributionWindow != "":
		return errors.New("attributionWindow needs campaign budget optimization, which adGroupBudgets turns off; omit one of them")
	case scheduleWindows > 0:
		return errors.New("schedule (dayparting) is a campaign setting Reddit documents only under campaign budget optimization, which adGroupBudgets turns off; omit one of them")
	case bidStrategy != "":
		return errors.New("a target cost or cost cap is a campaign bid Reddit documents only under campaign budget optimization, which adGroupBudgets turns off; omit one of them")
	}
	return nil
}

// adGroupBudgetMicros applies the campaign budget's amount rules to one ad-group budget.
func adGroupBudgetMicros(key string, amount float64) (int64, error) {
	if math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 || amount > redditMaxBudgetUSD {
		return 0, fmt.Errorf("%s.%s must be a finite number greater than zero and at most %s", FieldAdGroupBudgets, key, formatBudgetAmount(redditMaxBudgetUSD))
	}
	micros := toMicrodollars(amount)
	if micros <= 0 {
		return 0, fmt.Errorf("%s.%s rounds to zero micro-units; it must round to at least one", FieldAdGroupBudgets, key)
	}
	return micros, nil
}

// resolveAdGroupBudgets checks b against the ad groups the create makes (split or not) and against
// budgetUSD, which must be their total, and returns each ad group's goal_value. It does not apply
// the daily floor (ValidateAdGroupBudgetFloors).
func resolveAdGroupBudgets(b AdGroupBudgets, split bool, budgetUSD float64) (adGroupBudgetPlan, error) {
	var plan adGroupBudgetPlan
	if split {
		if b.AdGroup != 0 {
			return plan, fmt.Errorf("%s.%s is for a create with one ad group; this create targets subreddits and keywords, so it makes two: set %q and %q instead",
				FieldAdGroupBudgets, AdGroupBudgetKeyAdGroup, AdGroupBudgetKeyCommunities, AdGroupBudgetKeyKeywords)
		}
		var err error
		if plan.communities, err = adGroupBudgetMicros(AdGroupBudgetKeyCommunities, b.Communities); err != nil {
			return plan, err
		}
		if plan.keywords, err = adGroupBudgetMicros(AdGroupBudgetKeyKeywords, b.Keywords); err != nil {
			return plan, err
		}
	} else {
		if b.Communities != 0 || b.Keywords != 0 {
			return plan, fmt.Errorf("%s.%s and %s.%s are for a create with both subreddits and keywords, which makes two ad groups; this create makes one, so set %q instead",
				FieldAdGroupBudgets, AdGroupBudgetKeyCommunities, FieldAdGroupBudgets, AdGroupBudgetKeyKeywords, AdGroupBudgetKeyAdGroup)
		}
		var err error
		if plan.single, err = adGroupBudgetMicros(AdGroupBudgetKeyAdGroup, b.AdGroup); err != nil {
			return plan, err
		}
	}
	total := plan.communities + plan.keywords + plan.single
	if toMicrodollars(budgetUSD) != total {
		return plan, fmt.Errorf("budgetUsd %s must equal the total of %s, %s", formatBudgetAmount(budgetUSD), FieldAdGroupBudgets, formatBudgetAmount(float64(total)/1_000_000))
	}
	return plan, nil
}

// ResolveAdGroupBudgets is resolveAdGroupBudgets for a caller (the dispatch preflight) that checks
// before any client exists. Its error is a plain sentence.
func ResolveAdGroupBudgets(b AdGroupBudgets, split bool, budgetUSD float64) error {
	_, err := resolveAdGroupBudgets(b, split, budgetUSD)
	return err
}

// eachAdGroupBudget applies check to every ad-group budget b sets (a zero amount is unset), in
// key order, and names the ad group in the first refusal.
func eachAdGroupBudget(b AdGroupBudgets, check func(amount float64) error) error {
	for _, g := range []struct {
		key    string
		amount float64
	}{{AdGroupBudgetKeyCommunities, b.Communities}, {AdGroupBudgetKeyKeywords, b.Keywords}, {AdGroupBudgetKeyAdGroup, b.AdGroup}} {
		if g.amount == 0 {
			continue
		}
		if err := check(g.amount); err != nil {
			return fmt.Errorf("%s.%s: %w", FieldAdGroupBudgets, g.key, err)
		}
	}
	return nil
}

// ValidateAdGroupBudgetFloors holds every ad-group budget of b to Reddit's $5 daily minimum
// (ValidateBudgetFloor) for the flight from start to end: under CBO off each ad group's budget
// paces on its own, so each must clear the floor the campaign budget did.
func ValidateAdGroupBudgetFloors(b AdGroupBudgets, goalType string, start, end time.Time) error {
	return eachAdGroupBudget(b, func(amount float64) error { return ValidateBudgetFloor(amount, goalType, start, end) })
}

// ValidateAdGroupBudgetFloorsDates is ValidateAdGroupBudgetFloors for a create request's
// YYYY-MM-DD dates and budgetType, deriving the flight as ValidateBudgetFloorDates does.
func ValidateAdGroupBudgetFloorsDates(b AdGroupBudgets, budgetType, startDate, endDate string, now time.Time) error {
	return eachAdGroupBudget(b, func(amount float64) error {
		return ValidateBudgetFloorDates(amount, budgetType, startDate, endDate, now)
	})
}

// CheckSpendCapBudget refuses a spend cap on a campaign budget optimized create whose goalType is
// not DAILY_SPEND: Reddit documents spend_cap under CBO only with a daily budget (#1176). With CBO
// off either pacing is accepted. Its error is a plain sentence.
func CheckSpendCapBudget(goalType string, cboOff bool) error {
	if cboOff || goalType == GoalTypeDailySpend {
		return nil
	}
	return fmt.Errorf("%s needs %s \"%s\" or %s: Reddit does not take a spend cap on a campaign with one lifetime budget", FieldSpendCap, FieldBudgetType, BudgetTypeDaily, FieldAdGroupBudgets)
}

// SpendCapMicros encodes a campaign spend cap in micro-units: finite, above zero, at most the
// campaign budget's ceiling, and a whole number of micro-units (refused, never rounded). Its
// error is a plain sentence.
func SpendCapMicros(amount float64) (int64, error) {
	if math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 || amount > redditMaxBudgetUSD {
		return 0, fmt.Errorf("%s must be a finite number greater than zero and at most %s", FieldSpendCap, formatBudgetAmount(redditMaxBudgetUSD))
	}
	micros := toMicrodollars(amount)
	if float64(micros)/1_000_000 != amount || micros < 1 {
		return 0, fmt.Errorf("%s %s is not a whole number of micro-units; it is refused rather than rounded", FieldSpendCap, formatBudgetAmount(amount))
	}
	return micros, nil
}
