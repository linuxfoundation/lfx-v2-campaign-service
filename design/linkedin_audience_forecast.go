// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// LinkedIn audience forecast (#985, brief LC11): the audience size of the targeting a create would
// send, before anything is created.

// linkedInForecastGeoMax mirrors linkedin.MaxForecastGeoTargets.
const linkedInForecastGeoMax = 100

// LinkedInAdsAudienceForecastRequest is forecast-linkedin-ads-audience's body: linkedInConfig's
// targeting fields, validated by the create's rules.
var LinkedInAdsAudienceForecastRequest = Type("linkedin-ads-audience-forecast-request", func() {
	Attribute("geo_targets", ArrayOf(String, func() {
		Pattern(`^urn:li:geo:[0-9]+$`)
		Example("urn:li:geo:103644278")
	}), "The urn of each linkedInConfig.geoTargets entry (urn:li:geo:<id>, as the locations typeahead returns). Repeats are dropped.", func() {
		MinLength(1)
		MaxLength(linkedInForecastGeoMax)
	})
	Attribute("location_facet", String, "linkedInConfig.locationFacet: locations (recent or permanent location, the default) or profileLocations (permanent location only)", func() {
		Enum("locations", "profileLocations")
		Example("locations")
	})
	Attribute("targeting", LinkedInTargetingUpdate, "linkedInConfig.targeting, exactly as the create will send it")
	// MinLength(1) on each element: a JSON null element decodes to "" and would otherwise be
	// dropped as blank, where the create refuses it (checkTargetingShape).
	Attribute("employer_exclusions", ArrayOf(String, func() {
		MinLength(1)
		Example("urn:li:organization:1337")
	}), "linkedInConfig.employerExclusions, exactly as the create will send it (the self-serve ConfigMap list), so the count leaves out the same employers. A null or empty entry is refused, as the create refuses it. Unknown keys anywhere in the body are refused, as the create refuses them in linkedInConfig.targeting.", func() {
		MaxLength(200)
		Example([]string{"urn:li:organization:1337"})
	})
	Required("geo_targets", "targeting")
})

// LinkedInAdsAudienceForecast is the forecast's answer.
var LinkedInAdsAudienceForecast = Type("linkedin-ads-audience-forecast", func() {
	Attribute("below_minimum", Boolean, "true when LinkedIn reports fewer than minimum_audience members (it answers 0 then, to protect member privacy, and a campaign under it does not run): show \"under 300\", not a count", func() {
		Example(false)
	})
	Attribute("audience_count", Int64, "LinkedIn's estimate of the members the targeting matches, a rounded approximation (Audience Counts total). Absent when below_minimum: never 0.", func() {
		Example(25312600)
	})
	Attribute("minimum_audience", Int, "LinkedIn's documented minimum audience for a campaign to run", func() {
		Example(300)
	})
	Required("below_minimum", "minimum_audience")
})

// linkedInAdsAudienceForecastMethod declares forecast-linkedin-ads-audience in the connections
// service, beside the other LinkedIn create-form reads.
func linkedInAdsAudienceForecastMethod() {
	Method("forecast-linkedin-ads-audience", func() {
		Description("Forecast the audience size of a LinkedIn create's targeting before anything is created (#985): " +
			"LinkedIn's Audience Counts finder (GET /rest/audienceCounts?q=targetingCriteriaV2) for the targetingCriteria " +
			"the create would send, built by the create's own code from geo_targets, location_facet, targeting and " +
			"employer_exclusions, plus the en_US interface locale every create's campaign locale implies (unless targeting " +
			"names interfaceLocales). The targeting is checked by the create's own pre-flight first (the " +
			"LINKEDIN_ADS_TARGETING_ENABLED and create-only facet gates, the facet and value rules, the location facet), " +
			"refused with the create's sentence (400); geo_targets must be 1 to 100 distinct urn:li:geo:<id>. LinkedIn reports an audience under 300 " +
			"members as 0; that is answered below_minimum with no audience_count. Off unless LINKEDIN_ADS_AUDIENCE_FORECAST_ENABLED " +
			"is \"true\" (400, before any credential is resolved). Gated on campaign_manager of {project_id}, like the create; " +
			"ad segment targeting (audienceMatchingSegments, dynamicSegments) also needs global_marketing_ops, as on the create " +
			"(403 without it, 503 when the role cannot be checked), before any credential is resolved. " +
			"Credentials resolve as for the targeting typeahead; no ad account need be selected. Sent once: a 429 is not " +
			"retried and answers 503. POST only because the targeting is a nested body: a pure read, nothing is persisted " +
			"and nothing is sent to LinkedIn but the count request.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Extend(LinkedInAdsAudienceForecastRequest)
			Required("project_id", "geo_targets", "targeting")
		})
		Result(LinkedInAdsAudienceForecast)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("Forbidden", ForbiddenError, "Ad segment targeting without the global_marketing_ops role")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			POST("/projects/{project_id}/linkedin-ads/audience-forecast")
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
