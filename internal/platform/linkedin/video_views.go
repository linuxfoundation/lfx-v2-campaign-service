// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"errors"
	"fmt"
)

// LinkedIn Video views campaigns (#1000, LC6).
//
// Sources, li-lms-2026-11, consulted 2026-12-23:
//
//   - "Ad Budget Type Allowable Combinations", Objective Type Descriptions
//     (https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads-reporting/ad-budget-pricing-type-combinations?view=li-lms-2026-11):
//     VIDEO_VIEW, "get more people to watch their video ads", for Video and Video Carousel Sponsored
//     Content, allows NONE, MAX_VIDEO_VIEW, TARGET_COST_PER_VIDEO_VIEW and
//     CAP_COST_AND_MAXIMIZE_VIDEO_VIEWS. Its auto-bidding table: MAX_VIDEO_VIEW, "maximize the
//     campaign's number of video views", allowed objective VIDEO_VIEW.
//   - "Campaign Objectives", Campaign Objective API Mapping, Video Views
//     (https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads/account-structure/campaign-objectives?view=li-lms-2026-11):
//     objectiveType VIDEO_VIEW; Video (SINGLE_VIDEO, SPONSORED_VIDEO), goal Video views, cost type
//     "CPV (if MAX_VIDEO_VIEW)".
//   - "Create and Manage Campaigns"
//     (https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads/account-structure/create-and-manage-campaigns?view=li-lms-2026-11):
//     costType "CPV- Cost per view for video ads"; the video create example sends
//     "objectiveType": "VIDEO_VIEW", though the schema's objectiveType list writes VIDEO_VIEWS.
//
// SPELLING (#1000): the objective is sent as VIDEO_VIEW, singular, as the allowable combinations
// page, the Campaign Objectives mapping and the create example spell it. Not yet sent to a live
// account: the paused probe on #1000 checks VIDEO_VIEW and costType CPV with MAX_VIDEO_VIEW (the
// allowable combinations page also says auto-bidding is always CPM for legacy objectives) before the
// flag is turned on.
//
// DECISION (#1000): automatic bidding only — MAX_VIDEO_VIEW, costType CPV, no unitCost — for a video
// create (every variant a video, campaign format SINGLE_VIDEO). Image, carousel, text, document and
// boost creates are refused, as are a manual bid and a target cost (target cost and cost cap are
// LC7).

// The Video views objective and its automatic goal.
const (
	ObjectiveVideoView             = "VIDEO_VIEW"
	OptimizationTargetMaxVideoView = "MAX_VIDEO_VIEW"
	costTypeCPV                    = "CPV"
)

// nameObjectiveVideoViews is the campaign name's Objective segment for a Video views create.
const nameObjectiveVideoViews = "Video Views"

// ErrVideoViewsInvalid marks a Video views create refused before any request. Its sentences are
// service-authored.
var ErrVideoViewsInvalid = errors.New("linkedin: video views campaign not acceptable")

// ValidateVideoViews checks a VIDEO_VIEW create before any request: a video create (format
// normalised; video reports whether the variants are videos), automatic bidding, no target cost.
func ValidateVideoViews(format string, video bool, manualBid, targetCost float64) error {
	if format != FormatSingleImage || !video {
		return fmt.Errorf("%w: objective %s is created for video ads only (format %q with a videoAssetId on every variant), not for this create", ErrVideoViewsInvalid, ObjectiveVideoView, FormatSingleImage)
	}
	if manualBid != 0 {
		return fmt.Errorf("%w: objective %s is created with automatic bidding (%s) only; omit the manual bid", ErrVideoViewsInvalid, ObjectiveVideoView, OptimizationTargetMaxVideoView)
	}
	if targetCost != 0 {
		return fmt.Errorf("%w: objective %s is created with automatic bidding (%s) and no target cost; remove targetAmount", ErrVideoViewsInvalid, ObjectiveVideoView, OptimizationTargetMaxVideoView)
	}
	return nil
}

// videoViewsBidding is the campaign-create bidding for a validated VIDEO_VIEW create: costType CPV,
// MAX_VIDEO_VIEW, no unitCost.
func videoViewsBidding() campaignBiddingPlan {
	return campaignBiddingPlan{
		fields: map[string]any{
			"costType":               costTypeCPV,
			"optimizationTargetType": OptimizationTargetMaxVideoView,
		},
		objectiveType:      ObjectiveVideoView,
		optimizationTarget: OptimizationTargetMaxVideoView,
		nameObjective:      nameObjectiveVideoViews,
	}
}
