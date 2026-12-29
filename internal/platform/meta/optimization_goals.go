// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// The ad set optimization goals of #1159, beside each objective's own goal and traffic's
// LANDING_PAGE_VIEWS (delivery_options.go). Meta's pages, read 2026-12-24:
//
//   - Campaign, the objective mapping table
//     (https://developers.facebook.com/documentation/ads-commerce/marketing-api/reference/ad-campaign-group):
//     OUTCOME_AWARENESS takes REACH, IMPRESSIONS, AD_RECALL_LIFT and THRUPLAY, each with a page_id;
//     OUTCOME_TRAFFIC takes REACH, listed as LINK_CLICKS is with app fields only, and IMPRESSIONS, with
//     nothing; OUTCOME_LEADS on ON_AD takes QUALITY_LEAD with a page_id.
//   - The same page, on the older BRAND_AWARENESS objective, which the table maps to AD_RECALL_LIFT:
//     "all creatives should be either only images or only videos, not mixed".
//   - Billing events
//     (https://developers.facebook.com/docs/marketing-api/bidding/overview/billing-events): each of them
//     may be billed on IMPRESSIONS.
//   - Ad Set (https://developers.facebook.com/docs/marketing-api/reference/ad-campaign): "Writes to
//     [frequency_control_specs] are only available in ad sets where REACH and THRUPLAY are the
//     performance goal"; THRUPLAY delivers to people likely to play an ad to its end or for 15 seconds.
//
// Not verified against a live ad account.
const (
	OptimizationReach        = "REACH"
	OptimizationImpressions  = "IMPRESSIONS"
	OptimizationAdRecallLift = "AD_RECALL_LIFT"
	OptimizationThruPlay     = "THRUPLAY"
	OptimizationQualityLead  = "QUALITY_LEAD"
)

// optimizationGoals returns the goals metaConfig.optimizationGoal accepts for a normalized objective,
// its own goal first, or nil when the objective takes no choice. leads has one only with an Instant
// Form: without it, it runs as traffic on link clicks or optimizes for a website conversion. engagement has
// one only with a message app (#1228).
func optimizationGoals(objective string, leadForm, messageApp bool) []string {
	switch {
	case objective == "traffic":
		return []string{OptimizationLinkClicks, OptimizationLandingPageViews, OptimizationReach, OptimizationImpressions}
	case objective == "awareness":
		return []string{OptimizationReach, OptimizationImpressions, OptimizationAdRecallLift, OptimizationThruPlay}
	case objective == "leads" && leadForm:
		return []string{OptimizationLeadGeneration, OptimizationQualityLead}
	case objective == "engagement" && messageApp:
		return []string{OptimizationConversations, OptimizationLinkClicks}
	case objective == "conversions":
		return []string{OptimizationOffsiteConversions, OptimizationValue}
	}
	return nil
}

// NormalizeOptimizationGoal returns the ad set optimization_goal metaConfig.optimizationGoal asks
// for: "" for a blank value (the objective's own goal, unchanged), else the upper-cased goal when the
// objective (as CreateCampaign reads it, empty meaning traffic) accepts it. Any other goal is a refusal
// raised before any request.
func NormalizeOptimizationGoal(objective, leadFormID, messageApp, goal string) (string, error) {
	v := strings.ToUpper(strings.TrimSpace(goal))
	if v == "" {
		return "", nil
	}
	obj := defaultObjective(strings.ToLower(strings.TrimSpace(objective)))
	allowed := optimizationGoals(obj, strings.TrimSpace(leadFormID) != "", strings.TrimSpace(messageApp) != "")
	if allowed == nil {
		return "", creativeOptionInvalid("optimizationGoal", "applies only to the traffic, awareness and conversions objectives, to leads with a leadFormId and to engagement with a messageApp (objective is %s); omit it", domain.CallerValue(obj))
	}
	if !slices.Contains(allowed, v) {
		return "", creativeOptionInvalid("optimizationGoal", "%s is not one of %s", domain.CallerValue(goal), strings.Join(allowed, ", "))
	}
	return v, nil
}

// IsTrafficClickGoal reports whether goal is one of the two #550 goals, which only traffic accepts and
// which have their own deployment flag, as VALUE does (IsValueGoal). Every other goal is #1159's.
func IsTrafficClickGoal(goal string) bool {
	v := strings.ToUpper(strings.TrimSpace(goal))
	return v == OptimizationLinkClicks || v == OptimizationLandingPageViews
}

// CheckGoalDelivery refuses a frequency cap or a cost cap beside a chosen goal Meta does not take it
// with. The caps' own rules (NormalizeFrequencyCap, CheckCostCap) are checked apart. A blank goal is the
// objective's own, which those rules cover.
func CheckGoalDelivery(goal string, frequencyCap, costCap bool) error {
	v := strings.ToUpper(strings.TrimSpace(goal))
	if frequencyCap && v != "" && v != OptimizationReach && v != OptimizationThruPlay {
		return creativeOptionInvalid("frequencyCap", "Meta takes it only with optimizationGoal %s or %s, not %s; remove one of the two", OptimizationReach, OptimizationThruPlay, domain.CallerValue(v))
	}
	if costCap && (v == OptimizationReach || v == OptimizationImpressions) {
		return creativeOptionInvalid("costCap", "cannot be combined with optimizationGoal %s, which counts views of the ad and not a result with a cost; remove one of the two", v)
	}
	if costCap && v == OptimizationValue {
		return creativeOptionInvalid("costCap", "cannot be combined with optimizationGoal VALUE, which aims for purchase value; use minRoas for a floor on the return")
	}
	return nil
}

// CheckGoalCreatives refuses ads a chosen goal cannot run: THRUPLAY needs every ad to be a single video,
// and AD_RECALL_LIFT takes only images or only videos.
func CheckGoalCreatives(goal, format string, variants []AdVariant) error {
	v := strings.ToUpper(strings.TrimSpace(goal))
	if v != OptimizationThruPlay && v != OptimizationAdRecallLift {
		return nil
	}
	videos := 0
	for _, a := range variants {
		if variantHasVideo(a) {
			videos++
		}
	}
	if v == OptimizationAdRecallLift {
		if videos > 0 && videos < len(variants) {
			return creativeOptionInvalid("optimizationGoal", "%s needs ads that are all images or all videos, not a mix", v)
		}
		return nil
	}
	if f := strings.ToLower(strings.TrimSpace(format)); f == FormatCarousel || f == FormatBoost {
		return creativeOptionInvalid("optimizationGoal", "%s measures plays of a video ad and cannot be used with format %s", v, f)
	}
	if len(variants) == 0 || videos < len(variants) {
		return creativeOptionInvalid("optimizationGoal", "%s measures plays of a video, so every variant needs a videoAssetId", v)
	}
	return nil
}

// goalPromotedObject returns the promoted_object of an ad set with a chosen goal: awareness names the
// Page for every goal but its own REACH, which has always been sent without one. Any other ad set keeps
// the promoted object it has.
func goalPromotedObject(objective, goal, pageID string, promoted map[string]any) map[string]any {
	if objective == "awareness" && goal != "" && goal != OptimizationReach {
		return map[string]any{"page_id": pageID}
	}
	return promoted
}
