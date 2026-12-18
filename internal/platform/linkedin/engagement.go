// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"errors"
	"fmt"
)

// LinkedIn Engagement campaigns for image, video and carousel ads (#836).
//
// Before #836 objectiveType ENGAGEMENT was created only for a document ad (#665, documents.go),
// where it optimises for reach (MAX_REACH). #836 offers it for the formats LinkedIn lists under
// Engagement beside documents. Sources, li-lms-2026-11, consulted 2026-12-17:
//
//   - "Campaign Objectives", Campaign Objective API Mapping, Engagement
//     (https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads/account-structure/campaign-objectives?view=li-lms-2026-11):
//     Image, Carousel and Video (campaign.format STANDARD_UPDATE, CAROUSEL, SINGLE_VIDEO) have the
//     optimization goal "Engagement clicks" with bidding strategy MAX (optimizationTargetType
//     MAX_CLICK, "*CPM if MAX CLICK"), TGT (TARGET_COST_PER_CLICK) or MAN (ENHANCED_CONVERSION, CPC).
//     The Document row is Reach / MAX / MAX_REACH / CPM, which is what a document create keeps.
//   - "Ad Budget Type Allowable Combinations", Objective Type Descriptions
//     (https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads-reporting/ad-budget-pricing-type-combinations?view=li-lms-2026-11):
//     ENGAGEMENT, "Engage on sponsored content posts through campaign type formats including
//     Standard, Carousel, and Video", allows NONE, ENHANCED_CONVERSION, MAX_CLICK,
//     TARGET_COST_PER_CLICK and CAP_COST_AND_MAXIMIZE_CLICKS.
//
// DECISION (#836): an image, video or carousel ENGAGEMENT create is automatic bidding only —
// optimizationTargetType MAX_CLICK, costType CPM, no unitCost — LinkedIn's default "Engagement
// clicks" goal. A manual bid and a target cost (#674) are refused rather than sent: neither shape
// has been checked under ENGAGEMENT. Text Ads and boosted posts are not offered (LinkedIn lists
// neither under Engagement here; a boost sponsors a post whose campaign this service creates as
// Website visits). A document create is unchanged: ENGAGEMENT / MAX_REACH by default.

// nameObjectiveEngagement is the campaign name's Objective segment for every ENGAGEMENT create.
const nameObjectiveEngagement = "Engagement"

// ErrEngagementInvalid marks an ENGAGEMENT create refused before any request. Its sentences are
// service-authored.
var ErrEngagementInvalid = errors.New("linkedin: engagement campaign not acceptable")

// engagementFormat reports whether format (normalised) is one an image, video or carousel
// ENGAGEMENT create takes. A video create is FormatSingleImage with video variants.
func engagementFormat(format string) bool {
	return format == FormatSingleImage || format == FormatCarousel
}

// ValidateEngagement checks an ENGAGEMENT create of a non-document format (normalised) before any
// request: an image, video or carousel create, automatic bidding, no target cost.
func ValidateEngagement(format string, manualBid, targetCost float64) error {
	if !engagementFormat(format) {
		return fmt.Errorf("%w: objective %s is created for image, video and carousel ads (format %q or %q; a document ad is an engagement ad with the objective omitted), not for format %q", ErrEngagementInvalid, ObjectiveEngagement, FormatSingleImage, FormatCarousel, format)
	}
	if manualBid != 0 {
		return fmt.Errorf("%w: objective %s is created with automatic bidding (%s) only; omit the manual bid", ErrEngagementInvalid, ObjectiveEngagement, OptimizationTargetMaxClick)
	}
	if targetCost != 0 {
		return fmt.Errorf("%w: objective %s is created with automatic bidding (%s) and no target cost; remove targetAmount", ErrEngagementInvalid, ObjectiveEngagement, OptimizationTargetMaxClick)
	}
	return nil
}

// campaignBiddingFor is campaignBidding with the create's normalised format: ENGAGEMENT for an
// image, video or carousel create is "Engagement clicks" (MAX_CLICK, costType CPM); every other
// objective, and ENGAGEMENT for a document (MAX_REACH), is campaignBidding's.
func campaignBiddingFor(manualBid float64, objective, format string) (campaignBiddingPlan, error) {
	if objective != ObjectiveEngagement || format == FormatDocument {
		return campaignBidding(manualBid, objective)
	}
	if err := ValidateEngagement(format, manualBid, 0); err != nil {
		return campaignBiddingPlan{}, err
	}
	return campaignBiddingPlan{
		fields: map[string]any{
			"costType":               costTypeCPM,
			"optimizationTargetType": OptimizationTargetMaxClick,
		},
		objectiveType:      ObjectiveEngagement,
		optimizationTarget: OptimizationTargetMaxClick,
		nameObjective:      nameObjectiveEngagement,
	}, nil
}
