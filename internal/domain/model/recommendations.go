// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// CampaignRecommendations is one Google Ads campaign's recommendations and optimization score
// (#1098, C30 part 1), read live and never persisted.
type CampaignRecommendations struct {
	CampaignID         string
	PlatformCampaignID string
	Platform           Provider
	// CampaignType is Google's advertising_channel_type as sent.
	CampaignType string
	// OptimizationScore (0..1) and OptimizationScoreWeight are nil when Google did not compute
	// them; they are absent on the wire, never zero.
	OptimizationScore       *float64
	OptimizationScoreWeight *float64
	// Currency is the ISO 4217 code every impact CostMicros is in, "" when Google named none.
	Currency string
	// ReadAt is when the platform was read, set by the adapter.
	ReadAt          time.Time
	Recommendations []Recommendation
	// Truncated reports that the campaign had more recommendations than Recommendations carries.
	Truncated bool
}

// Recommendation is one of Google's recommendations. Type is Google's RecommendationType as sent
// (an open set). Impact is nil when Google gave no estimate.
type Recommendation struct {
	ResourceName string
	Type         string
	Dismissed    bool
	Impact       *RecommendationImpact
}

// RecommendationImpact is Google's weekly estimate without (Base) and with (Potential) the
// recommendation; either side is nil when Google gave none.
type RecommendationImpact struct {
	Base      *RecommendationMetrics
	Potential *RecommendationMetrics
}

// RecommendationMetrics is one side of the estimate; a nil field is one Google did not estimate.
type RecommendationMetrics struct {
	Impressions      *float64
	Clicks           *float64
	CostMicros       *int64
	Conversions      *float64
	ConversionsValue *float64
}

// Recommendation change actions (#1098, C30 part 2).
const (
	RecommendationActionApply   = "apply"
	RecommendationActionDismiss = "dismiss"
)

// Recommendation change outcomes.
const (
	// RecommendationOutcomeApplied: the KEYWORD recommendation was applied and its keyword read
	// back in the ad group.
	RecommendationOutcomeApplied = "APPLIED"
	// RecommendationOutcomeDismissed: the dismiss was sent and read back.
	RecommendationOutcomeDismissed = "DISMISSED"
	// RecommendationOutcomeAlreadyDismissed: a dismiss of a recommendation Google already holds
	// dismissed; nothing was sent.
	RecommendationOutcomeAlreadyDismissed = "ALREADY_DISMISSED"
)

// GoogleRecommendationChange is one apply or dismiss request.
type GoogleRecommendationChange struct {
	ResourceName string
	Action       string
}

// GoogleRecommendationChangeResult is what the change did. Keyword is set for an applied KEYWORD
// recommendation: the keyword as read back in the ad group, with Google's criterion id.
type GoogleRecommendationChangeResult struct {
	ResourceName string
	Type         string
	Action       string
	Outcome      string
	Keyword      *RecommendationKeyword
}

// RecommendationKeyword is an applied keyword. MatchType is Exact, Phrase or Broad.
type RecommendationKeyword struct {
	Text        string
	MatchType   string
	AdGroupID   string
	CriterionID string
}
