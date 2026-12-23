// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// LinkedInAudienceForecastQuery is a LinkedIn audience forecast (#985): the targeting a create
// would send, in linkedInConfig's own shapes, so the forecast validates it by the same rules.
type LinkedInAudienceForecastQuery struct {
	// GeoURNs are the urn:li:geo:<id> values of linkedInConfig.geoTargets.
	GeoURNs []string
	// LocationFacet is linkedInConfig.locationFacet: "" or "locations", or "profileLocations".
	LocationFacet string
	// Include and Exclude are linkedInConfig.targeting.
	Include []map[string][]string
	Exclude map[string][]string
	// EmployerExclusions is linkedInConfig.employerExclusions.
	EmployerExclusions []string
	// BidPricing, when set, also asks for the suggested bid of the campaign the create would make
	// (#1005). Nil asks for the audience size only.
	BidPricing *LinkedInBidPricingQuery
}

// LinkedInBidPricingQuery is the bidding a LinkedIn create would choose (#1005), in
// linkedInConfig's own words.
type LinkedInBidPricingQuery struct {
	// AdAccountID is linkedInConfig.adAccountId: "" for the connection's account.
	AdAccountID string
	// Format is linkedInConfig.format ("" is single_image).
	Format string
	// Objective is linkedInConfig.objective ("" lets the bidding strategy decide).
	Objective string
	// AwarenessGoal is linkedInConfig.awarenessGoal.
	AwarenessGoal string
	// Manual is linkedInConfig.bidding.strategy "manual".
	Manual bool
	// DailyBudgetUSD is the daily budget LinkedIn sizes the suggestion for; nil sends none.
	DailyBudgetUSD *float64
}

// Money is one amount of a LinkedIn price, as LinkedIn sent it.
type Money struct {
	Amount       string
	CurrencyCode string
}

// LinkedInBidPricing is LinkedIn's price for the campaign the create would make (#1005): the
// request's bidding enums, then each amount LinkedIn answered (nil when it left one out).
type LinkedInBidPricing struct {
	AccountID              string
	CampaignType           string
	BidType                string
	ObjectiveType          string
	OptimizationTargetType string
	SuggestedBidDefault    *Money
	SuggestedBidMin        *Money
	SuggestedBidMax        *Money
	BidLimitMin            *Money
	BidLimitMax            *Money
	DailyBudgetDefault     *Money
	DailyBudgetMin         *Money
	DailyBudgetMax         *Money
}

// LinkedInAudienceForecast is a forecast's answer. AudienceCount is LinkedIn's rounded member
// count, and is 0 exactly when BelowMinimum: LinkedIn reports fewer than 300 members as 0, so a
// zero is never a count.
type LinkedInAudienceForecast struct {
	AudienceCount int64
	BelowMinimum  bool
	// BidPricing is set exactly when the query asked for it.
	BidPricing *LinkedInBidPricing
}
