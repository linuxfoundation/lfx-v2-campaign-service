// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Google Ads location read and change (get-/update-google-locations, C18 / G30, #1060). Kept in
// its own file and declared by googleLocationsMethods() (called from the briefs Service in
// brief.go), as the bid strategy change is.

// GoogleLocations is a Google Ads campaign's location targeting as Google reports it.
var GoogleLocations = Type("google-locations", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id", func() { Example("21345678901") })
	Attribute("channel_type", String, "Google's advertising_channel_type (SEARCH, DISPLAY, DEMAND_GEN, PERFORMANCE_MAX, VIDEO, ...).", func() { Example("SEARCH") })
	Attribute("geo_targets", ArrayOf(String), "The targeted locations, as Google geo target constant ids, sorted. After a change it is the campaign read again.", func() {
		Example([]string{"2826", "2840"})
	})
	Attribute("excluded_geo_targets", ArrayOf(String), "The excluded locations, as Google geo target constant ids, sorted.", func() {
		Example([]string{"2250"})
	})
	Attribute("proximity_targets", Int, "How many radius targets the campaign holds. They are never changed here, and one keeps the campaign bounded when no location is targeted.", func() { Example(0) })
	Attribute("editable", Boolean, "Whether update-google-locations accepts this campaign: false when it was not created by this service, is removed, is Demand Gen (locations sit on its ad groups), is a channel this service does not create, or holds a location criterion that is not ENABLED.", func() { Example(true) })
	Attribute("added", Int, "On a change, how many location criteria were created. 0 on a read and when nothing changed.", func() { Example(1) })
	Attribute("removed", Int, "On a change, how many location criteria were removed. 0 on a read and when nothing changed.", func() { Example(1) })
	Required("campaign_id", "platform_campaign_id", "channel_type", "geo_targets", "excluded_geo_targets", "proximity_targets", "editable", "added", "removed")
})

// googleLocationsErrorsDoc is the error contract the read and the change share.
const googleLocationsErrorsDoc = "Google Ads only: a campaign on any other platform is **400**. **409** when the campaign is not " +
	"provisioned, its recorded Google id cannot address a request, it does not record the customer it was created under " +
	"(re-dispatch), it belongs to a different customer than the project's connection, or the connection has no ad account " +
	"selected or is not usable. **404** with no connection, or when Google holds no campaign with this id. **500** when " +
	"the LF system connection is missing or unusable or credentials cannot be decrypted. **503** when Google could not be " +
	"read or its answer could not be trusted."

// googleLocationsMethods declares the read and the change inside the briefs Service.
func googleLocationsMethods() {
	Method("get-google-locations", func() {
		Description("Read a Google Ads campaign's LOCATIONS (C18 / G30, #1060): its targeted and excluded geo target " +
			"constants, how many radius targets it holds, and whether update-google-locations accepts it. Demand Gen is " +
			"**409** (its locations sit on its ad groups, which this read does not cover). Two GAQL reads; " +
			"nothing is persisted and nothing is written, so there is no feature flag. " + googleLocationsErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(GoogleLocations)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-locations")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("update-google-locations", func() {
		Description("Set a live Google Ads campaign's LOCATIONS (C18 / G30, #1060). geo_targets is the full new targeted " +
			"list and excluded_geo_targets, when sent, the full new excluded list (leave it out to keep the current " +
			"exclusions; send clear_excluded_geo_targets true, or [] over raw HTTP, to clear them). Entries follow the create path (googleAdsConfig.geoTargets): ISO country " +
			"codes from its map or numeric geo target constant ids, at most 500 per list, never one place both targeted " +
			"and excluded. The current criteria are read, and what to remove and what to create are sent in ONE atomic " +
			"campaignCriteria:mutate. Search, Display, Performance Max and Video only. Languages, radius targets and the " +
			"presence setting are left as they are. A campaign already targeting exactly as asked is answered with no " +
			"write; otherwise the locations are read again after the write and that read is returned. Nothing is " +
			"persisted on the campaign row. " +
			"**400** for a request fault: an unknown country code or malformed id, a place both targeted and excluded, a " +
			"change that would leave the campaign with no location (no targeted location and no radius target), Google's " +
			"definite refusal, or while GOOGLE_ADS_LOCATION_UPDATE_ENABLED is not \"true\" (before Google is contacted). " +
			"**409** also when the campaign was not created by this service, is REMOVED in Google Ads, is Demand Gen " +
			"(its locations sit on its ad groups), is a channel this service does not create, holds a location criterion " +
			"that is not ENABLED, or Google did not report its status or channel; nothing was changed. Also **409** " +
			"while another write to the campaign is in progress (retry). **503** when the change is unconfirmed, including when the read " +
			"after the write does not show it: read the locations again before retrying. " + googleLocationsErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Attribute("geo_targets", ArrayOf(String, func() { MaxLength(32) }), "The full list of locations to target: ISO country codes (US, GB, ...) or numeric geo target constant ids.", func() {
				MaxLength(500)
				Example([]string{"US", "1014044"})
			})
			Attribute("excluded_geo_targets", ArrayOf(String, func() { MaxLength(32) }), "The full list of locations to exclude, in the same vocabulary. Leave it out (or send null) to keep the current exclusions; to clear them send clear_excluded_geo_targets true (or [] over raw HTTP).", func() {
				MaxLength(500)
				Example([]string{"FR"})
			})
			Attribute("clear_excluded_geo_targets", Boolean, "True to remove every exclusion. Use it rather than an empty excluded_geo_targets from a generated client, which drops an empty list. Refused (400) together with a non-empty excluded_geo_targets.", func() {
				Default(false)
				Example(false)
			})
			Required("project_id", "brief_id", "campaign_id", "geo_targets")
		})
		Result(GoogleLocations)
		commonBriefErrors()
		HTTP(func() {
			PUT("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-locations")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}
