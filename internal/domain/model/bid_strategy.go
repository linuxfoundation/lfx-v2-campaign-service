// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// GoogleBidStrategy is a Google Ads campaign's bidding as Google reports it (G27, #954), in the
// create path's strategy vocabulary.
type GoogleBidStrategy struct {
	// ChannelType is Google's advertising_channel_type (SEARCH, DISPLAY, ...).
	ChannelType string
	// GoogleType is Google's bidding_strategy_type, verbatim.
	GoogleType string
	// Strategy is the create path's name for it (manual-cpc, maximize-clicks,
	// maximize-conversions, target-cpa, maximize-conversion-value, target-roas); empty for a
	// strategy the create path does not offer or a portfolio strategy.
	Strategy string
	// Portfolio is true when a portfolio (shared) bid strategy governs the campaign.
	Portfolio bool
	// TargetCPA is the target CPA in whole units of the account currency; 0 when none.
	TargetCPA float64
	// TargetROAS is the target ROAS ratio; 0 when none.
	TargetROAS float64
	// AllowedStrategies is the create path's strategy set for the campaign's channel, sorted;
	// empty when the campaign cannot be changed here.
	AllowedStrategies []string
}

// BidStrategyChange is a requested Google Ads bid strategy change (G27): the create path's
// strategy name and its optional target (0 = none).
type BidStrategyChange struct {
	Strategy   string
	TargetCPA  float64
	TargetROAS float64
}
