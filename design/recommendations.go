// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Recommendations read (get-campaign-recommendations, #1098): Google brief item C30 part 1, gap
// G35. Kept in its own file and declared by recommendationsMethod() (called from the briefs
// Service in brief.go), as the placements read is.

// recommendationMetricsExample is a possible side of an impact estimate.
var recommendationMetricsExample = map[string]any{
	"impressions": 1200.0, "clicks": 48.0, "cost_micros": 52000000, "conversions": 2.5,
}

// recommendationRowExample is a possible row, shared by the row type's example and the
// envelope's so the two cannot disagree.
var recommendationRowExample = map[string]any{
	"resource_name": "customers/1234567890/recommendations/0123456789", "type": "KEYWORD", "dismissed": false,
	"impact": map[string]any{"base": recommendationMetricsExample, "potential": map[string]any{
		"impressions": 1500.0, "clicks": 61.0, "cost_micros": 64000000, "conversions": 3.1,
	}},
}

// RecommendationMetrics is one side of Google's weekly impact estimate.
var RecommendationMetrics = Type("recommendation-metrics", func() {
	Attribute("impressions", Float64, "Estimated weekly impressions. ABSENT when Google did not estimate it.", func() { Example(1200.0) })
	Attribute("clicks", Float64, "Estimated weekly clicks. ABSENT when Google did not estimate it.", func() { Example(48.0) })
	Attribute("cost_micros", Int64, "Estimated weekly cost in micro-units of `currency`. ABSENT when Google did not estimate it.", func() { Example(52000000) })
	Attribute("conversions", Float64, "Estimated weekly conversions. ABSENT when Google did not estimate it.", func() { Example(2.5) })
	Attribute("conversions_value", Float64, "Estimated weekly conversion value. ABSENT when Google did not estimate it.", func() { Example(0.0) })
	Example(recommendationMetricsExample)
})

// RecommendationImpact is Google's estimate without and with the recommendation applied.
var RecommendationImpact = Type("recommendation-impact", func() {
	Attribute("base", RecommendationMetrics, "The campaign's estimate as it is (recommendation.impact.base_metrics). ABSENT when Google gave none.")
	Attribute("potential", RecommendationMetrics, "The estimate with the recommendation applied (recommendation.impact.potential_metrics). ABSENT when Google gave none.")
})

// RecommendationRow is one recommendation.
var RecommendationRow = Type("recommendation-row", func() {
	Attribute("resource_name", String, "Google's resource name of the recommendation, customers/{customer}/recommendations/{id}; the handle an apply or dismiss names.", func() {
		Example("customers/1234567890/recommendations/0123456789")
	})
	Attribute("type", String, "Google's RecommendationType as sent (for example KEYWORD, CAMPAIGN_BUDGET, TARGET_CPA_OPT_IN, RESPONSIVE_SEARCH_AD). An open set: a value Google adds later passes through unchanged; UNSPECIFIED when Google sent none.", func() {
		Example("KEYWORD")
	})
	Attribute("dismissed", Boolean, "Whether the recommendation was dismissed", func() { Example(false) })
	Attribute("impact", RecommendationImpact, "Google's impact estimate. ABSENT when Google gave none.")
	Required("resource_name", "type", "dismissed")
	Example(recommendationRowExample)
})

// CampaignRecommendations is the read's envelope.
var CampaignRecommendations = Type("campaign-recommendations", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id that was read", func() { Example("21345678901") })
	Attribute("platform", String, "The campaign's platform", func() {
		Enum("google-ads")
		Example("google-ads")
	})
	Attribute("campaign_type", String, "The campaign's type as Google holds it (campaign.advertising_channel_type), as sent", func() { Example("SEARCH") })
	Attribute("optimization_score", Float64, "Google's optimization score for the campaign, 0 to 1 (campaign.optimization_score). ABSENT when Google did not compute one.", func() {
		Minimum(0)
		Maximum(1)
		Example(0.82)
	})
	Attribute("optimization_score_weight", Float64, "The campaign's weight in the account's optimization score (campaign.optimization_score_weight). ABSENT when Google did not compute one.", func() {
		Minimum(0)
		Example(12.5)
	})
	Attribute("currency", String, "ISO 4217 currency of every `cost_micros`, the customer's own (customer.currency_code). ABSENT when Google named none.", func() {
		Pattern(`^[A-Z]{3}$`)
		Example("USD")
	})
	Attribute("read_at", String, "When Google was read (RFC 3339, UTC)", func() {
		Format(FormatDateTime)
		Example("2026-12-23T10:00:00Z")
	})
	Attribute("recommendations", ArrayOf(RecommendationRow), "The campaign's recommendations, by type then resource name; at most 100. Empty when Google has none. When `truncated`, these are the first 100 Google returned, not the first 100 in this order.", func() {
		Example([]map[string]any{recommendationRowExample})
	})
	Attribute("truncated", Boolean, "True when the campaign had more than 100 recommendations", func() { Example(false) })
	Required("campaign_id", "platform_campaign_id", "platform", "campaign_type", "read_at", "recommendations", "truncated")
	Example(map[string]any{
		"campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff", "platform_campaign_id": "21345678901",
		"platform": "google-ads", "campaign_type": "SEARCH", "optimization_score": 0.82, "optimization_score_weight": 12.5,
		"currency": "USD", "read_at": "2026-12-23T10:00:00Z",
		"recommendations": []map[string]any{recommendationRowExample}, "truncated": false,
	})
})

// recommendationsMethod declares get-campaign-recommendations inside the briefs Service.
func recommendationsMethod() {
	Method("get-campaign-recommendations", func() {
		Description("Read Google's RECOMMENDATIONS and the OPTIMIZATION SCORE of one Google Ads campaign of any type " +
			"(#1098, C30 part 1). One GAQL query on `campaign` (only ENABLED or PAUSED; its type, " +
			"optimization_score, optimization_score_weight and the customer's currency), then one on `recommendation` " +
			"filtered on recommendation.campaign: each row's resource name, type, dismissed flag and impact estimate. " +
			"Every row must name this campaign and customer, because the Google Ads customer is shared across " +
			"foundations. A figure Google did not give is absent, never zero. A pure read: nothing is persisted and " +
			"nothing but the reads is sent to Google, so there is no feature flag. " +
			"**400** for a campaign on any other platform. **409** when the campaign is not provisioned, does not " +
			"record the customer it was created under (re-dispatch), belongs to a different customer than the " +
			"project's connection, or the connection has no ad account selected or is not usable. **404** with no " +
			"connection, or when Google holds no ENABLED or PAUSED campaign with this id. **500** when the LF system " +
			"connection is missing or unusable or credentials cannot be decrypted. **503** when Google could not be " +
			"read or its answer could not be trusted (a campaign with no type, a score outside 0..1, a row for another " +
			"campaign or customer, a repeated recommendation, or an unusable figure).")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(CampaignRecommendations)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/recommendations")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}

// GoogleRecommendationKeyword is the keyword an applied KEYWORD recommendation added.
var GoogleRecommendationKeyword = Type("google-recommendation-keyword", func() {
	Attribute("text", String, "The keyword as read back in the ad group", func() { Example("ebpf observability") })
	Attribute("match_type", String, "Exact, Phrase or Broad", func() {
		Enum("Exact", "Phrase", "Broad")
		Example("Phrase")
	})
	Attribute("ad_group_id", String, "The ad group it was added to, one this service created for the campaign", func() {
		Pattern(`^[1-9][0-9]{0,18}$`)
		Example("176216228")
	})
	Attribute("criterion_id", String, "Google's criterion id of the keyword", func() { Example("4012345678") })
	Required("text", "match_type", "ad_group_id", "criterion_id")
})

// GoogleRecommendationChange is the change's result.
var GoogleRecommendationChange = Type("google-recommendation-change", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id", func() { Example("21345678901") })
	Attribute("resource_name", String, "The recommendation acted on", func() {
		Example("customers/1234567890/recommendations/0123456789")
	})
	Attribute("type", String, "Google's RecommendationType as read", func() { Example("KEYWORD") })
	Attribute("action", String, "The action requested", func() {
		Enum("apply", "dismiss")
		Example("apply")
	})
	Attribute("outcome", String, "APPLIED: applied and the keyword read back in the ad group. DISMISSED: dismissed and read back. ALREADY_DISMISSED: Google already held it dismissed; nothing was sent.", func() {
		Enum("APPLIED", "DISMISSED", "ALREADY_DISMISSED")
		Example("APPLIED")
	})
	Attribute("keyword", GoogleRecommendationKeyword, "For APPLIED: the keyword added. ABSENT otherwise.")
	Required("campaign_id", "platform_campaign_id", "resource_name", "type", "action", "outcome")
})

// changeGoogleRecommendationMethod declares change-google-recommendation inside the briefs
// Service (#1098, C30 part 2).
func changeGoogleRecommendationMethod() {
	Method("change-google-recommendation", func() {
		Description("APPLY or DISMISS one Google recommendation of a live Google Ads campaign this service created (#1098, " +
			"C30 part 2). The recommendation is named by the resource name the recommendations read returns, read again " +
			"and proved to be this campaign's. **Apply** is allowed for KEYWORD recommendations only, the one type whose " +
			"change this service already makes (the keyword add): the keyword goes to the ad group Google names, which " +
			"must be one this service created, under the keyword add's rules, with NO bid, so the ad group's bidding " +
			"applies; it also needs GOOGLE_ADS_KEYWORD_ADD_ENABLED. Every other type is refused, including every type " +
			"that changes a budget or a bid strategy. **Dismiss** is allowed for any type: it changes nothing that " +
			"serves. One recommendations:apply or recommendations:dismiss call, sent once, then a read back (the keyword " +
			"in the ad group, or the recommendation dismissed or gone). Nothing is persisted on the campaign row. " +
			"**400** while GOOGLE_ADS_RECOMMENDATIONS_APPLY_ENABLED is not \"true\" (before Google is contacted), for a " +
			"malformed resource name, a type that is not applied, a keyword the keyword add would refuse, or Google's " +
			"definite refusal. **409** when the campaign is not provisioned, does not record its customer, belongs to " +
			"another customer, was not created by this service, is REMOVED, is not Search (apply), or the recommendation " +
			"is dismissed (apply), names an ad group this service did not create, or its keyword is already there; also " +
			"while another write to the campaign is in progress (retry). **404** with no connection, when Google holds no " +
			"such campaign, or no such recommendation for this campaign (including another campaign's). **500** for the LF system connection or credentials. **503** when " +
			"the change is unconfirmed, including when the read after it does not show it: read the recommendations " +
			"again before retrying.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Attribute("recommendation_resource_name", String, "customers/{customer}/recommendations/{id}, as the recommendations read returns it", func() {
				MinLength(1)
				MaxLength(512)
				Example("customers/1234567890/recommendations/0123456789")
			})
			Attribute("action", String, "apply or dismiss", func() {
				Enum("apply", "dismiss")
				Example("dismiss")
			})
			Required("project_id", "brief_id", "campaign_id", "recommendation_resource_name", "action")
		})
		Result(GoogleRecommendationChange)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/recommendations/changes")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}
