// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Google Ads bid strategy read and change (get-/update-google-bid-strategy, G27, #954). Kept in
// its own file and declared by googleBidStrategyMethods() (called from the briefs Service in
// brief.go), as the search terms read is.

// googleBidStrategyNames is the create path's strategy vocabulary (googleAdsConfig.biddingStrategy).
var googleBidStrategyNames = []any{"manual-cpc", "maximize-clicks", "maximize-conversions", "target-cpa", "maximize-conversion-value", "target-roas"}

// GoogleBidStrategy is a Google Ads campaign's bidding as Google reports it.
var GoogleBidStrategy = Type("google-bid-strategy", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id", func() { Example("21345678901") })
	Attribute("channel_type", String, "Google's advertising_channel_type (SEARCH, DISPLAY, DEMAND_GEN, PERFORMANCE_MAX, VIDEO, ...).", func() { Example("SEARCH") })
	Attribute("google_type", String, "Google's bidding_strategy_type, verbatim. Absent when Google did not report one. After a change it is the campaign read again.", func() { Example("MAXIMIZE_CONVERSIONS") })
	Attribute("strategy", String, "The create path's name for the strategy: target-cpa for maximize conversions with a target CPA, target-roas for maximize conversion value with a target ROAS. Absent for a strategy update-google-bid-strategy does not offer (target impression share is create-only), or a portfolio strategy.", func() {
		Enum(googleBidStrategyNames...)
		Example("target-cpa")
	})
	Attribute("portfolio", Boolean, "True when a portfolio (shared) bid strategy governs the campaign; it cannot be changed here.", func() { Example(false) })
	Attribute("target_cpa", Float64, "Target CPA in whole units of the ad account's currency. Absent when none.", func() { Example(25.0) })
	Attribute("target_roas", Float64, "Target ROAS as a ratio (4.0 means 400%). Absent when none.", func() { Example(4.0) })
	Attribute("allowed_strategies", ArrayOf(String), "The strategies the create path sends on this campaign's channel, sorted: the ones update-google-bid-strategy accepts. Empty when the campaign cannot be changed here (not created by this service, removed, portfolio, or a channel this service does not create).", func() {
		Example([]string{"manual-cpc", "maximize-clicks", "maximize-conversion-value", "maximize-conversions", "target-cpa", "target-roas"})
	})
	Required("campaign_id", "platform_campaign_id", "channel_type", "portfolio", "allowed_strategies")
})

// googleBidStrategyErrorsDoc is the error contract the read and the change share.
const googleBidStrategyErrorsDoc = "Google Ads only: a campaign on any other platform is **400**. **409** when the campaign is not " +
	"provisioned, its recorded Google id cannot address a request, it does not record the customer it was created under " +
	"(re-dispatch), it belongs to a different customer than the project's connection, or the connection has no ad account " +
	"selected or is not usable. **404** with no connection, or when Google holds no campaign with this id. **500** when " +
	"the LF system connection is missing or unusable or credentials cannot be decrypted. **503** when Google could not be " +
	"read or its answer could not be trusted."

// googleBidStrategyMethods declares the read and the change inside the briefs Service.
func googleBidStrategyMethods() {
	Method("get-google-bid-strategy", func() {
		Description("Read a Google Ads campaign's BID STRATEGY and target (G27, #954): Google's bidding_strategy_type, the " +
			"create path's name for it, the target CPA or ROAS, whether a portfolio strategy governs it, and the strategies " +
			"update-google-bid-strategy accepts on its channel. One GAQL read; nothing is persisted and nothing is written, " +
			"so there is no feature flag. " + googleBidStrategyErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(GoogleBidStrategy)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-bid-strategy")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("update-google-bid-strategy", func() {
		Description("Change a live Google Ads campaign's BID STRATEGY and/or its target (G27, #954) in ONE campaigns:mutate " +
			"that writes the strategy field and nothing else. The strategies and targets are the create path's " +
			"(googleAdsConfig.biddingStrategy, targetCpa, targetRoas) for the campaign's channel, which is read from Google: " +
			"Search takes all six; Display all but manual-cpc; Performance Max the four conversion strategies; Demand Gen " +
			"maximize-clicks, maximize-conversions, target-cpa and maximize-conversion-value (no target ROAS); Video " +
			"maximize-conversions and target-cpa. target-cpa and target-roas REQUIRE their target, a target on a strategy " +
			"that carries none is refused, and the bounds are the create path's (target CPA 0.01 to 1000000 in the account " +
			"currency, target ROAS 0.01 to 1000 as a ratio). A maximize-conversions or maximize-conversion-value change with " +
			"no target clears the campaign's target. An ad group's stored CPC bid is left as it is (Google bids it only " +
			"under manual-cpc; set it with update-campaign-bid). A campaign already bidding exactly as asked is answered " +
			"with no write; otherwise the campaign is read again after the write and that read is returned. Nothing is " +
			"persisted on the campaign row. " +
			"**400** for a request fault: an unknown strategy or one the channel does not take, a missing, misplaced or " +
			"out-of-range target, Google's definite refusal, or while GOOGLE_ADS_BID_STRATEGY_UPDATE_ENABLED is not \"true\" " +
			"(before Google is contacted). **409** also when the campaign was not created by this service (it was adopted, or its row records no budget " +
			"this service made), is REMOVED in Google Ads, is on a " +
			"portfolio strategy, or Google did not report its status or channel; nothing was changed. **503** when the " +
			"change is unconfirmed, including when the read after the write does not show the change: read the strategy " +
			"again before retrying. " + googleBidStrategyErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Attribute("strategy", String, "The strategy to set, in the create path's vocabulary.", func() {
				Enum(googleBidStrategyNames...)
				Example("target-cpa")
			})
			Attribute("target_cpa", Float64, "Target CPA in whole units of the ad account's currency, for target-cpa (required) or maximize-conversions (optional).", func() {
				Minimum(0)
				Maximum(1000000)
				Example(25.0)
			})
			Attribute("target_roas", Float64, "Target ROAS as a ratio (4.0 means 400%), for target-roas (required) or maximize-conversion-value (optional).", func() {
				Minimum(0)
				Maximum(1000)
				Example(4.0)
			})
			Required("project_id", "brief_id", "campaign_id", "strategy")
		})
		Result(GoogleBidStrategy)
		commonBriefErrors()
		HTTP(func() {
			PATCH("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-bid-strategy")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}
