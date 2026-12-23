// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"errors"
	"fmt"
)

// LinkedIn Brand awareness campaigns (#983, LC5).
//
// Sources, li-lms-2026-11, consulted 2026-12-22:
//
//   - "Ad Budget Type Allowable Combinations", Objective Type Descriptions
//     (https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads-reporting/ad-budget-pricing-type-combinations?view=li-lms-2026-11):
//     BRAND_AWARENESS allows NONE, MAX_IMPRESSION, TARGET_COST_PER_IMPRESSION and
//     CAP_COST_AND_MAXIMIZE_IMPRESSIONS. Its auto-bidding table: MAX_IMPRESSION, "maximize the
//     campaign's number of impressions", allowed objectives BRAND_AWARENESS, CREATIVE_ENGAGEMENT,
//     WEBSITE_TRAFFIC. "For auto-bidding campaigns ... the costType is always CPM."
//   - "Create and Manage Campaigns", auto-bidding parameters
//     (https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads/account-structure/create-and-manage-campaigns?view=li-lms-2026-11):
//     MAX_IMPRESSION, and MAX_REACH, "Optimize towards the number of unique member accounts that
//     are shown your ads". Objective-based optimization: Brand awareness "Optimizes for reach or
//     impressions".
//   - "Campaign Objectives", Campaign Objective API Mapping, Brand Awareness
//     (https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads/account-structure/campaign-objectives?view=li-lms-2026-11):
//     Image and Video (STANDARD_UPDATE, SINGLE_VIDEO): Reach, MAX, MAX_REACH, CPM; Impressions,
//     MAX, "MAX_IMPRESSIONS", CPM. Carousel: Impressions, MAX, CPM; its Reach row names no target.
//     Text, Spotlight and Follower: Impressions, manual only.
//
// SPELLING (#983): the impressions goal is sent as MAX_IMPRESSION, singular. Both API enum tables
// (the allowable combinations page and the auto-bidding parameters table) spell it so; only the UI
// mapping table writes MAX_IMPRESSIONS. Not yet sent to a live account: the paused probe on #983
// checks it, and MAX_REACH under BRAND_AWARENESS (which the allowable combinations page does not
// list for this objective), before the flag is turned on.
//
// DECISION (#983): automatic bidding only — costType CPM, no unitCost. The goal is required, never
// defaulted. Image and video creates take either goal; carousel takes impressions only. Text,
// document and boost creates are refused, as are a manual bid and a target cost (manual CPM,
// target cost and cost cap are LC7).

// The Brand awareness objective and its two automatic goals.
const (
	ObjectiveBrandAwareness         = "BRAND_AWARENESS"
	OptimizationTargetMaxImpression = "MAX_IMPRESSION"
)

// The linkedInConfig.awarenessGoal values (#983), exactly.
const (
	AwarenessGoalReach       = "reach"
	AwarenessGoalImpressions = "impressions"
)

// FieldAwarenessGoal is the option's name, as linkedInConfig spells it.
const FieldAwarenessGoal = "awarenessGoal"

// nameObjectiveBrandAwareness is the campaign name's Objective segment for a Brand awareness create.
// Both goals share it; the name-reuse lookup tells them apart by the reported target.
const nameObjectiveBrandAwareness = "Awareness"

// ErrBrandAwarenessInvalid marks a Brand awareness create refused before any request. Its sentences
// are service-authored.
var ErrBrandAwarenessInvalid = errors.New("linkedin: brand awareness campaign not acceptable")

// brandAwarenessTarget maps an awarenessGoal to its optimizationTargetType; "" when not one.
func brandAwarenessTarget(goal string) string {
	switch goal {
	case AwarenessGoalReach:
		return OptimizationTargetMaxReach
	case AwarenessGoalImpressions:
		return OptimizationTargetMaxImpression
	}
	return ""
}

// ValidateBrandAwareness checks a BRAND_AWARENESS create before any request: the goal, the format
// (normalised), automatic bidding and no target cost. goal is linkedInConfig.awarenessGoal.
func ValidateBrandAwareness(format, goal string, manualBid, targetCost float64) error {
	if brandAwarenessTarget(goal) == "" {
		return fmt.Errorf("%w: objective %s requires %s %q (%s) or %q (%s)", ErrBrandAwarenessInvalid, ObjectiveBrandAwareness,
			FieldAwarenessGoal, AwarenessGoalReach, OptimizationTargetMaxReach, AwarenessGoalImpressions, OptimizationTargetMaxImpression)
	}
	switch format {
	case FormatSingleImage:
	case FormatCarousel:
		if goal == AwarenessGoalReach {
			return fmt.Errorf("%w: objective %s on a carousel create optimises for impressions only; use %s %q", ErrBrandAwarenessInvalid, ObjectiveBrandAwareness, FieldAwarenessGoal, AwarenessGoalImpressions)
		}
	default:
		return fmt.Errorf("%w: objective %s is created for image, video and carousel ads (format %q or %q), not for format %q", ErrBrandAwarenessInvalid, ObjectiveBrandAwareness, FormatSingleImage, FormatCarousel, format)
	}
	if manualBid != 0 {
		return fmt.Errorf("%w: objective %s is created with automatic bidding only; omit the manual bid", ErrBrandAwarenessInvalid, ObjectiveBrandAwareness)
	}
	if targetCost != 0 {
		return fmt.Errorf("%w: objective %s is created with automatic bidding and no target cost; remove targetAmount", ErrBrandAwarenessInvalid, ObjectiveBrandAwareness)
	}
	return nil
}

// brandAwarenessBidding is the campaign-create bidding for a validated BRAND_AWARENESS create:
// costType CPM, the goal's optimizationTargetType, no unitCost.
func brandAwarenessBidding(goal string) campaignBiddingPlan {
	target := brandAwarenessTarget(goal)
	return campaignBiddingPlan{
		fields: map[string]any{
			"costType":               costTypeCPM,
			"optimizationTargetType": target,
		},
		objectiveType:      ObjectiveBrandAwareness,
		optimizationTarget: target,
		nameObjective:      nameObjectiveBrandAwareness,
	}
}
