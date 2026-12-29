// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Meta audience estimate (#1128): the estimated audience size of the ad set a create would send,
// before anything is created.

// MetaAdsAudienceEstimate is the estimate's answer.
var MetaAdsAudienceEstimate = Type("meta-ads-audience-estimate", func() {
	Attribute("account_id", String, "The Meta ad account the estimate was made for: the account a Meta create for this project uses", func() {
		Example("act_193556282970417")
	})
	Attribute("status", String, "available: Meta gave a size, in the two bounds. not_ready: Meta is still filling the audience; ask again later. unavailable: Meta gives no size for this targeting, which does not mean nobody matches.", func() {
		Enum("available", "not_ready", "unavailable")
		Example("available")
	})
	Attribute("audience_size_lower_bound", Int64, "Meta's estimate of the people active in the past month who match, lower bound. Present only when status is available.", func() {
		Example(1200000)
	})
	Attribute("audience_size_upper_bound", Int64, "Meta's estimate of the people active in the past month who match, upper bound. Present only when status is available.", func() {
		Example(1400000)
	})
	Attribute("countries", ArrayOf(String), "The whole countries targeted, as the create would send them: a geoTargets entry Meta does not accept, or that needs a regional declaration, is left out, and US stands in when no place is named. Empty when only regions, cities, postal codes or metro areas are targeted.", func() {
		Example([]string{"US", "CA"})
	})
	Required("account_id", "status", "countries")
	Example(map[string]any{
		"account_id": "act_193556282970417", "status": "available",
		"audience_size_lower_bound": 1200000, "audience_size_upper_bound": 1400000, "countries": []string{"US", "CA"},
	})
})

// metaAdsAudienceEstimateMethod declares estimate-meta-ads-audience in the connections service, beside
// the other Meta create-form reads.
func metaAdsAudienceEstimateMethod() {
	Method("estimate-meta-ads-audience", func() {
		Description("Estimate the audience size of a Meta create before anything is created (#1128): one read of the ad " +
			"account's delivery_estimate for the targeting, optimization goal and promoted object the create would send. " +
			"metaConfig is the create's config.metaConfig, and is checked and built by the create's own code: a refusal is " +
			"the create's 400, an option whose create flag is off included, and the create's reads of interests, " +
			"behaviors, work positions, locations, custom audiences, block lists and the lead form run first. Only the " +
			"fields that decide the audience are used: geoTargets, targeting, placements, advantagePlacements, objective, " +
			"optimizationGoal, pixelId, conversionEvent, customConversionId, leadFormId, callPhoneNumber, messageApp, specialAdCategories, specialAdCategoryCountries and " +
			"brandSafety. The EU DSA disclosures are not required. Off (400) unless META_AUDIENCE_ESTIMATE_ENABLED is " +
			"\"true\". Gated on campaign_manager of {project_id}, like the create; targeting.customAudiences, " +
			"targeting.excludedCustomAudiences, leadFormId, customConversionId, boostInstagramMedia, partnerPageId, " +
			"partnerInstagramUserId, brandSafety.excludedPublisherListIds and the pixelId of " +
			"a leads objective with a conversionEvent (and of the conversions objective while " +
			"META_CONVERSIONS_PIXEL_ROLE_ENABLED is \"true\", #1171) also need " +
			"global_marketing_ops, as on the create (403 without it, 503 when the role cannot be checked). Credentials " +
			"resolve as for a create. 503 when Meta's answer is not usable. POST only because the targeting is a nested " +
			"body: a pure read, nothing is persisted and nothing is written to Meta.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("metaConfig", Any, "The create's config.metaConfig object (see create-campaigns)", func() {
				Example(map[string]any{"objective": "traffic", "geoTargets": []string{"US", "CA"}, "targeting": map[string]any{"ageMin": 25}})
			})
			Required("project_id", "metaConfig")
		})
		Result(MetaAdsAudienceEstimate)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("Forbidden", ForbiddenError, "An input that names a shared Meta account resource without the global_marketing_ops role")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			POST("/projects/{project_id}/meta-ads/audience-estimate")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Response(StatusOK)
			Response("Forbidden", StatusForbidden)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})
}
