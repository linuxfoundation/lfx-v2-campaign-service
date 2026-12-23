// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// MetaAdSet is one ad set under a Meta campaign, read live (LFXV2-2665, list-meta-ad-sets). It is
// never persisted.
type MetaAdSet struct {
	ID string
	// Listed is false for an ad set that delivered in the window but that the ad-set listing did
	// not return (deleted or archived upstream since): only its counters are known.
	Listed          bool
	Name            *string
	Status          *string
	EffectiveStatus *string
	BidStrategy     *string
	// BudgetType is BudgetDaily or BudgetLifetime; nil when the ad set holds no budget of its own
	// (Campaign Budget Optimization) or was not listed.
	BudgetType *BudgetType
	// BudgetAmount is the ad set's budget in whole units of the account currency, rendered with
	// two decimals from the minor units Meta reports. nil when there is no ad-set budget or the
	// currency's minor-unit scale is not known — never a guessed scale.
	BudgetAmount *string
	Impressions  int64
	Clicks       int64
	// CostMicros is spend over the window in micros of MetaAdSets.Currency.
	CostMicros int64
	Ctr        float64
	// Recorded marks the ad set this service created for the campaign (the row's recorded ad set
	// id). An adopted row records none, so no ad set is marked.
	Recorded bool
	// DeliberatelyPaused marks the recorded ad set when the campaign row holds a deliberate pause
	// of it made through toggle-meta-ad-set-status (model.MetaAdSetHeldPaused): a campaign ACTIVATE
	// leaves it PAUSED until it is resumed through that lever. The row's record, not Meta's.
	DeliberatelyPaused bool
	// Issues is the ad set's issues_info (Meta brief E4), nil when Meta reported none.
	Issues []MetaDeliveryIssue
	// Learning is the ad set's learning phase (#993), nil when Meta reported none.
	Learning *MetaLearningPhase
}

// MetaLearningPhase is a Meta ad set's learning_stage_info (#993): Status is LEARNING, SUCCESS or
// FAIL; Conversions counts since the last significant edit, nil when not reported and on SUCCESS.
type MetaLearningPhase struct {
	Status      string
	Conversions *int64
}

// MetaAdReviewReason is one entry of a Meta ad's ad_review_feedback (Meta brief E4): Scope is
// "global" or the placement it applies to (e.g. instagram), Key Meta's reason key, Description its
// text. Free text from Meta, bounded and stripped of control characters.
type MetaAdReviewReason struct {
	Scope       string
	Key         string
	Description string
}

// MetaDeliveryIssue is one entry of a Meta ad's or ad set's issues_info (Meta brief E4). Code is
// nil when Meta sent none; Type is HARD_ERROR or SOFT_ERROR, "" when absent.
type MetaDeliveryIssue struct {
	Code    *int64
	Summary string
	Message string
	Type    string
	Level   string
}

// MetaAdSets is the ad-set read for one campaign.
type MetaAdSets struct {
	CampaignID         string
	PlatformCampaignID string
	Window             MetricsWindow
	Currency           string
	ReadAt             time.Time
	AdSets             []MetaAdSet
}

// Meta ad-set status-toggle outcomes (toggle-meta-ad-set-status). A definite failure is an
// error, never an outcome.
const (
	// MetaAdSetApplied — Meta confirmed the write.
	MetaAdSetApplied = "APPLIED"
	// MetaAdSetUnconfirmed — the single write may or may not have been applied.
	MetaAdSetUnconfirmed = "UNCONFIRMED"
	// MetaAdSetAlreadyInState — the pre-write read showed the requested status; nothing was sent.
	MetaAdSetAlreadyInState = "ALREADY_IN_STATE"
)

// Meta ad-set run states, in Meta's own vocabulary (the toggle's request enum).
const (
	MetaAdSetStatusActive = "ACTIVE"
	MetaAdSetStatusPaused = "PAUSED"
)

// MetaAdSetStatusResult is a toggle-meta-ad-set-status outcome that is not a definite failure.
type MetaAdSetStatusResult struct {
	AdSetID string
	// Outcome is MetaAdSetApplied or MetaAdSetAlreadyInState. (UNCONFIRMED travels as an error
	// implementing Unconfirmed() so it is never mistaken for success; the service renders it.)
	Outcome string
	// PreviousStatus is the configured status the pre-write read observed.
	PreviousStatus string
}

// MetaAd is one ad under a Meta ad set, read live (decision D7 first step, list-meta-ads). It is
// never persisted.
type MetaAd struct {
	ID string
	// Listed is false for an ad that delivered in the window but that the ad listing did not
	// return (deleted or archived upstream since, or beyond the listing cap when Truncated): only
	// its counters are known.
	Listed          bool
	Name            *string
	Status          *string
	EffectiveStatus *string
	CreativeID      *string
	CreativeName    *string
	Impressions     int64
	Clicks          int64
	// CostMicros is spend over the window in micros of MetaAds.Currency.
	CostMicros int64
	Ctr        float64
	// DeliberatelyPaused marks an ad of the campaign's recorded ad set whose deliberate pause, made
	// through toggle-meta-ad-status, is on record (model.MetaAdHeldPaused): a campaign ACTIVATE
	// leaves it PAUSED until it is resumed through that lever (#550, gap 14). The row's record, not
	// Meta's.
	DeliberatelyPaused bool
	// ReviewReasons and Issues say why Meta disapproved the ad or is not delivering it (Meta
	// brief E4); nil when Meta reported none.
	ReviewReasons []MetaAdReviewReason
	Issues        []MetaDeliveryIssue
	// QualityRanking, EngagementRateRanking and ConversionRateRanking are the ad's Insights
	// rankings over the window, verbatim (Meta brief E5); nil when Meta reported none.
	QualityRanking        *string
	EngagementRateRanking *string
	ConversionRateRanking *string
}

// MetaAdStatusResult is a toggle-meta-ad-status outcome that is not a definite failure (#550,
// gap 14). Outcome is MetaAdSetApplied or MetaAdSetAlreadyInState — the ad lever shares the ad-set
// lever's outcome vocabulary.
type MetaAdStatusResult struct {
	AdID           string
	Outcome        string
	PreviousStatus string
}

// MetaAds is the ad read for one ad set of one campaign.
type MetaAds struct {
	CampaignID         string
	PlatformCampaignID string
	AdSetID            string
	Window             MetricsWindow
	Currency           string
	ReadAt             time.Time
	// Truncated is true when the ad listing hit its page cap: Ads is not every ad of the ad set.
	Truncated bool
	Ads       []MetaAd
}
