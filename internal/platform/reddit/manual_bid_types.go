// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// ---------------------------------------------------------------------------
// Bid types beyond CPC: manual CPM and CPV15 bids, and the 15-second video bid type (#943, #882)
//
// Reddit's Ads API v3 OpenAPI document (https://ads-api.reddit.com/api/v3/openapi.json, fetched
// 2026-12-20) gives:
//   - components_enums_optimization_goal x-enumDescriptions: VIDEO_VIEW_15S "For campaigns and ad
//     groups, requires a bid_type of CPV15". This service sent CPM for every video campaign (#882);
//     it sends CPV15 only when CampaignInput.VideoCPV15 is set (the dispatcher's
//     REDDIT_VIDEO_CPV15_ENABLED) or the create carries a manual CPV15 bid. VIDEO_VIEW_6S documents
//     no bid type, so it keeps CPM.
//   - campaign bid_strategy (components_schema_campaign_create_manual): BIDLESS, MAXIMIZE_VOLUME,
//     TARGET_CPX only. MANUAL_BIDDING is an AD GROUP strategy (components_schema_ad_group_manual).
//     So a new manual CPM or CPV bid is offered only with campaign budget optimization off
//     (#902's adGroupBudgets), where the campaign carries no bidding and each ad group carries
//     MANUAL_BIDDING, its bid_type and bid_value. The existing manual CPC bid on a CBO campaign is
//     #881's question and is not changed here.
//   - ad group bid_value: "Must be between $3.50 and $100 USD when bid_type is CPM".
//
// None of it has been exercised against a live account, which is why the dispatcher admits a
// manual CPM or CPV bid only behind REDDIT_MANUAL_CPM_CPV_ENABLED.
// ---------------------------------------------------------------------------

// The bid types this package sends besides BidTypeCPC.
const (
	BidTypeCPM   = "CPM"
	BidTypeCPV15 = "CPV15"
)

// Reddit's documented CPM bid range, in the account currency's major units. The spec states USD,
// and this service treats a Reddit account's currency as USD, as MinDailySpendUSD (budget_floor.go)
// already does; a non-USD account would need both reconsidered.
const (
	minCPMBid = 3.50
	maxCPMBid = 100.0
)

// createBidType is the bid_type a create sends for this objective and resolved optimization goal:
// the objective's own (redditObjectiveParams), except that a traffic campaign's LANDING_PAGE_VISIT
// goal bids CPM, which Reddit requires (paused prod create, 2026-12-29: "Bid type must be CPM for this
// campaign budget optimized Landing Page Optimization campaign", #1175), and a VIDEO_VIEW_15S goal bids CPV15 when
// cpv15 is set (CampaignInput.VideoCPV15), which Reddit's spec requires on the campaign and the ad
// group alike (#882). cpv15 is a deployment choice until a live create confirms it: unset, the
// payload is exactly as before (CPM).
func createBidType(objective, optimizationGoal string, cpv15 bool) string {
	if cpv15 && objective == "video_views" && optimizationGoal == "VIDEO_VIEW_15S" {
		return BidTypeCPV15
	}
	if objective == "traffic" && optimizationGoal == trafficGoalLandingPage {
		return BidTypeCPM
	}
	return redditObjectiveParams[objective].bidType
}

// ManualBidSupported reports whether a campaign with this objective, video goal and campaign
// budget optimization setting can be created with a manual bid, and the bid type the bid would be
// in. Traffic bids CPC with CBO on or off (ManualCPCBidSupported). Awareness (CPM) and a 15-second
// video-views goal (CPV15) need CBO off (cboOff), because MANUAL_BIDDING is not a campaign
// strategy. objective is resolved the way CreateCampaign resolves it (empty = conversions).
func ManualBidSupported(objective, videoGoal string, cboOff bool) (string, bool) {
	if objective == "" {
		objective = defaultRedditObjective
	}
	if ManualCPCBidSupported(objective) {
		return BidTypeCPC, true
	}
	if !cboOff {
		return "", false
	}
	switch objective {
	case "awareness":
		return BidTypeCPM, true
	case "video_views":
		if strings.ToUpper(strings.TrimSpace(videoGoal)) == "VIDEO_VIEW_15S" {
			return BidTypeCPV15, true
		}
	}
	return "", false
}

// manualBidUnsupported is the service-authored refusal for a manual bid ManualBidSupported refuses.
func manualBidUnsupported(objective string) error {
	return &bidAmountError{msg: fmt.Sprintf("a manual bid needs objective traffic (cost per click), or, with per-ad-group budgets, objective awareness (cost per thousand impressions) or video_views with the VIDEO_VIEW_15S goal (cost per 15-second view); %s cannot carry one", domain.CallerValue(objective))}
}

// CheckManualBidTrafficGoal refuses a manual bid with the LANDING_PAGE_VISIT traffic goal: a traffic
// campaign's manual bid is a cost per click, and Reddit takes that goal only with a CPM bid type
// (#1175). Its error is a service-authored sentence.
func CheckManualBidTrafficGoal(goal string) error {
	if strings.ToUpper(strings.TrimSpace(goal)) == trafficGoalLandingPage {
		return &bidAmountError{msg: "a manual cost-per-click bid cannot be used with trafficGoal LANDING_PAGE_VISIT, which Reddit bids per thousand impressions; use automatic bidding or the CLICKS goal"}
	}
	return nil
}

// CheckManualBidRange applies Reddit's documented range for the bid type to a manual bid: a CPM
// bid must be between $3.50 and $100; the other types document none here. Its error is a
// service-authored sentence.
func CheckManualBidRange(bidType string, amount float64) error {
	if bidType == BidTypeCPM && (amount < minCPMBid || amount > maxCPMBid) {
		return &bidAmountError{msg: "a manual cost-per-thousand-impressions bid must be between 3.50 and 100 in the account currency (Reddit documents $3.50 to $100)"}
	}
	return nil
}
