// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"errors"
	"fmt"
	"strings"
)

// ---------------------------------------------------------------------------
// More bidding at create (#1014): manual CPM, cost cap, and the allowable-combination guard.
//
// SOURCES (LinkedIn Marketing API, li-lms-2026-11, consulted 2026-12-23):
//   - "Create and Manage Campaigns", Optimization of Campaigns. NONE and ENHANCED_CONVERSION "keep
//     a campaign in manual bidding mode"; its Website Traffic table lists STANDARD_UPDATE with
//     "CPM | NONE | CPM" beside "CPC | NONE | CPC", so a manual bid may be charged per impression.
//     Cost cap: "Setting one of the following options for optimizationTargetType activates cost
//     cap bidding ... costType is CPM for all of the options": CAP_COST_AND_MAXIMIZE_CLICKS,
//     _IMPRESSIONS, _VIDEO_VIEWS and _LEADS. unitCost is "cost cap (for cost cap bidding)", and
//     "For manual bidding, target cost, or cost cap bidding types, if unitCost is 0, the campaign
//     does not deliver."
//   - "Ad Budget Type Allowable Combinations", Objective Type Descriptions: the targets each
//     objectiveType allows (allowedTargets below). CAP_COST_AND_MAXIMIZE_LEADS is listed under no
//     objective this service creates, so it is not offered.
//
// DECISIONS (#1014). Manual CPM is offered where this service already creates a manual campaign
// (Website visits and Website conversions, every format but text and document); cost cap where the
// combinations table allows it (Website visits and image, video or carousel Engagement for clicks,
// Brand awareness for impressions, Video views for video views). Everything else is refused before
// any POST. NOT live-probed: the paused probe on #1014 checks each body before the dispatcher's
// LINKEDIN_ADS_BID_OPTIONS_ENABLED goes on; this package does not read the flag.
// ---------------------------------------------------------------------------

const (
	// ManualCostTypeCPM is linkedInConfig.manualCostType's one value: a manual bid charged per
	// 1,000 impressions (costType CPM) instead of per click.
	ManualCostTypeCPM = "CPM"

	OptimizationTargetCapCostClicks      = "CAP_COST_AND_MAXIMIZE_CLICKS"
	OptimizationTargetCapCostImpressions = "CAP_COST_AND_MAXIMIZE_IMPRESSIONS"
	OptimizationTargetCapCostVideoViews  = "CAP_COST_AND_MAXIMIZE_VIDEO_VIEWS"
)

// ErrBidOptionsInvalid marks a create refused for its manual cost type, its cost cap, or a
// bidding combination LinkedIn does not allow (#1014). Every sentence is service-authored.
var ErrBidOptionsInvalid = errors.New("linkedin: bidding option not acceptable")

// allowedTargets is "Ad Budget Type Allowable Combinations" for the objectives this service
// creates, plus the two pairings it already sends from the Campaign Objectives page: MAX_REACH
// under ENGAGEMENT (a document create, #665) and under BRAND_AWARENESS (goal reach, #983).
var allowedTargets = map[string][]string{
	ObjectiveWebsiteVisit:      {OptimizationTargetNone, OptimizationTargetMaxClick, OptimizationTargetEnhancedConversion, "TARGET_COST_PER_CLICK", OptimizationTargetCapCostClicks},
	ObjectiveWebsiteConversion: {OptimizationTargetNone, OptimizationTargetEnhancedConversion, OptimizationTargetMaxConversion},
	ObjectiveLeadGeneration:    {OptimizationTargetNone, OptimizationTargetEnhancedConversion, OptimizationTargetMaxLead, "MAX_QUALIFIED_LEAD"},
	ObjectiveEngagement:        {OptimizationTargetNone, OptimizationTargetEnhancedConversion, OptimizationTargetMaxClick, "TARGET_COST_PER_CLICK", OptimizationTargetCapCostClicks, OptimizationTargetMaxReach},
	ObjectiveBrandAwareness:    {OptimizationTargetNone, OptimizationTargetMaxImpression, "TARGET_COST_PER_IMPRESSION", OptimizationTargetCapCostImpressions, OptimizationTargetMaxReach},
	ObjectiveVideoView:         {OptimizationTargetNone, OptimizationTargetMaxVideoView, "TARGET_COST_PER_VIDEO_VIEW", OptimizationTargetCapCostVideoViews},
}

// costType is the costType the plan sends ("" when it sends none).
func (p campaignBiddingPlan) costType() string {
	s, _ := p.fields["costType"].(string)
	return s
}

// isCostCapTarget reports whether target is a cost cap optimizationTargetType.
func isCostCapTarget(target string) bool {
	return strings.HasPrefix(target, "CAP_COST_AND_")
}

// bidsAnAmount reports whether target is a bidding type whose unitCost must be above zero:
// manual, target cost or cost cap ("if unitCost is 0, the campaign does not deliver").
func bidsAnAmount(target string) bool {
	return manualBiddingTarget(target) || strings.HasPrefix(target, "TARGET_COST_PER_") || isCostCapTarget(target)
}

// withManualCostType charges a manual plan per impression (costType CPM) when costType is
// ManualCostTypeCPM; "" returns the plan unchanged, so a create without it sends what it did
// before #1014. Refused on an automatic plan, under any objective but Website visits or Website
// conversions, and on a text create.
func withManualCostType(plan campaignBiddingPlan, costType, format string) (campaignBiddingPlan, error) {
	if costType == "" {
		return plan, nil
	}
	if costType != ManualCostTypeCPM {
		return campaignBiddingPlan{}, fmt.Errorf("%w: manualCostType must be %q", ErrBidOptionsInvalid, ManualCostTypeCPM)
	}
	if !manualBiddingTarget(plan.optimizationTarget) {
		return campaignBiddingPlan{}, fmt.Errorf("%w: manualCostType %s applies to manual bidding only; send a manual bid or remove manualCostType", ErrBidOptionsInvalid, ManualCostTypeCPM)
	}
	if plan.objectiveType != ObjectiveWebsiteVisit && plan.objectiveType != ObjectiveWebsiteConversion {
		return campaignBiddingPlan{}, fmt.Errorf("%w: manualCostType %s is offered under %s and %s only, not %s", ErrBidOptionsInvalid, ManualCostTypeCPM, ObjectiveWebsiteVisit, ObjectiveWebsiteConversion, plan.objectiveType)
	}
	if format == FormatText {
		return campaignBiddingPlan{}, fmt.Errorf("%w: manualCostType %s is not offered for a text create", ErrBidOptionsInvalid, ManualCostTypeCPM)
	}
	fields := make(map[string]any, len(plan.fields))
	for k, v := range plan.fields {
		fields[k] = v
	}
	fields["costType"] = costTypeCPM
	plan.fields = fields
	return plan, nil
}

// costCapTarget is the cost cap target LinkedIn allows for an automatic plan's objective and
// target, or "" when it allows none this service offers.
func costCapTarget(plan campaignBiddingPlan) string {
	switch {
	case plan.objectiveType == ObjectiveWebsiteVisit && plan.optimizationTarget == OptimizationTargetMaxClick,
		plan.objectiveType == ObjectiveEngagement && plan.optimizationTarget == OptimizationTargetMaxClick:
		return OptimizationTargetCapCostClicks
	case plan.objectiveType == ObjectiveBrandAwareness && plan.optimizationTarget == OptimizationTargetMaxImpression:
		return OptimizationTargetCapCostImpressions
	case plan.objectiveType == ObjectiveVideoView && plan.optimizationTarget == OptimizationTargetMaxVideoView:
		return OptimizationTargetCapCostVideoViews
	}
	return ""
}

// withCostCap turns an automatic plan into cost cap bidding (#1014): the matching CAP_COST_AND_*
// target, costType CPM, and unitCost = the cap in USD at whole cents (validateCentAmount, refused
// rather than rounded). capUsd 0 returns the plan unchanged. Refused on a manual plan, beside a
// target cost, and where costCapTarget finds none: Website conversions and Lead generation (not in
// the combinations table), a document (MAX_REACH), and Brand awareness goal reach (the cap
// maximises impressions).
func withCostCap(plan campaignBiddingPlan, capUsd float64) (campaignBiddingPlan, error) {
	if capUsd == 0 {
		return plan, nil
	}
	if manualBiddingTarget(plan.optimizationTarget) {
		return campaignBiddingPlan{}, fmt.Errorf("%w: a cost cap applies to automatic bidding only; remove the manual bid or the cost cap", ErrBidOptionsInvalid)
	}
	if plan.targetCost != "" {
		return campaignBiddingPlan{}, fmt.Errorf("%w: a cost cap and a target cost are both unitCost; send one of them", ErrBidOptionsInvalid)
	}
	target := costCapTarget(plan)
	if target == "" {
		return campaignBiddingPlan{}, fmt.Errorf("%w: LinkedIn offers no cost cap for %s with %s; cost cap is offered for website visits, image, video or carousel engagement, brand awareness with goal impressions, and video views", ErrBidOptionsInvalid, plan.objectiveType, plan.optimizationTarget)
	}
	wire, err := ValidateCostCap(capUsd)
	if err != nil {
		return campaignBiddingPlan{}, err
	}
	fields := make(map[string]any, len(plan.fields)+1)
	for k, v := range plan.fields {
		fields[k] = v
	}
	fields["costType"] = costTypeCPM
	fields["optimizationTargetType"] = target
	fields["unitCost"] = map[string]any{"amount": wire, "currencyCode": "USD"}
	plan.fields = fields
	plan.optimizationTarget = target
	plan.costCap = wire
	return plan, nil
}

// ValidateCostCap is ValidateBidAmount for a cost cap (#1014): finite, above zero, at most the
// contract ceiling, a whole number of cents, refused rather than rounded.
func ValidateCostCap(amount float64) (string, error) {
	return validateCentAmount(amount, "cost cap")
}

// checkBiddingCombination refuses, before any POST, a plan whose objectiveType and
// optimizationTargetType LinkedIn does not allow together (allowedTargets), and a manual, target
// cost or cost cap plan without a unitCost above zero. An objective outside allowedTargets is
// left to campaignBidding, which refuses it first.
func checkBiddingCombination(plan campaignBiddingPlan) error {
	allowed, known := allowedTargets[plan.objectiveType]
	if !known {
		return nil
	}
	ok := false
	for _, t := range allowed {
		if t == plan.optimizationTarget {
			ok = true
			break
		}
	}
	if !ok {
		return fmt.Errorf("%w: LinkedIn does not allow optimizationTargetType %s under objectiveType %s", ErrBidOptionsInvalid, plan.optimizationTarget, plan.objectiveType)
	}
	if bidsAnAmount(plan.optimizationTarget) {
		cost, _ := plan.fields["unitCost"].(map[string]any)
		amount, _ := cost["amount"].(string)
		if amount == "" || strings.Trim(amount, "0.") == "" {
			return fmt.Errorf("%w: optimizationTargetType %s needs a unitCost above zero (LinkedIn does not deliver a campaign at 0)", ErrBidOptionsInvalid, plan.optimizationTarget)
		}
	}
	return nil
}
