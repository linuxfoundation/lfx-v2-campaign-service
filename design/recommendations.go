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
