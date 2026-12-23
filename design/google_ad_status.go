// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Google Ads per-ad pause/resume and the ad list (list-google-ads, toggle-google-ad-status; C17
// step 1, G31, #1021). Kept in its own file and declared by googleAdStatusMethods() (called from
// the briefs Service in brief.go), as the bid strategy lever is.

// GoogleCampaignAd is one ad of a Google Ads campaign.
var GoogleCampaignAd = Type("google-campaign-ad", func() {
	Attribute("ad_group_id", String, "Google's ad group id", func() { Example("150000000001") })
	Attribute("ad_group_name", String, "The ad group's name as Google reports it", func() { Example("Search - KubeCon NA") })
	Attribute("ad_group_status", String, "The ad group's status as Google reports it (ENABLED, PAUSED, REMOVED)", func() { Example("ENABLED") })
	Attribute("ad_id", String, "Google's ad id (unique together with its ad group)", func() { Example("700000000001") })
	Attribute("ad_type", String, "Google's ad type, verbatim (RESPONSIVE_SEARCH_AD, RESPONSIVE_DISPLAY_AD, ...)", func() { Example("RESPONSIVE_SEARCH_AD") })
	Attribute("status", String, "The ad's status as Google reports it (ENABLED, PAUSED, REMOVED)", func() { Example("ENABLED") })
	Attribute("deliberately_paused", Boolean, "True when this service holds a DELIBERATE pause of the ad (toggle-google-ad-status), so toggle-campaign-status ACTIVE leaves it PAUSED. This service's record, not Google's.", func() { Example(false) })
	Attribute("ad_group_deliberately_paused", Boolean, "True when this service holds a DELIBERATE pause of the ad's ad group (toggle-google-ad-group-status, #1111), so toggle-campaign-status ACTIVE leaves the group PAUSED. This service's record, not Google's.", func() { Example(false) })
	Required("ad_group_id", "ad_group_status", "ad_id", "status", "deliberately_paused", "ad_group_deliberately_paused")
})

// GoogleCampaignAds is the result of list-google-ads.
var GoogleCampaignAds = Type("google-campaign-ads", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id", func() { Example("21345678901") })
	Attribute("ads", ArrayOf(GoogleCampaignAd), "Every ad of the campaign, REMOVED ones included, by ad group then ad. Empty on Performance Max, which has no ads.")
	Attribute("etag", String, "ETag header value: the campaign row's version, for the If-Match of toggle-google-ad-status and toggle-google-ad-group-status.")
	Required("campaign_id", "platform_campaign_id", "ads")
})

// GoogleAdStatusChange is the outcome of toggle-google-ad-status.
var GoogleAdStatusChange = Type("google-ad-status-change", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("ad_group_id", String, "The ad's ad group id", func() { Example("150000000001") })
	Attribute("ad_id", String, "The ad id whose status was addressed", func() { Example("700000000001") })
	Attribute("requested_status", String, "The status requested", func() {
		Enum("ACTIVE", "PAUSED")
		Example("PAUSED")
	})
	Attribute("previous_status", String, "The ad's status the pre-write read observed, in Google's vocabulary (ENABLED or PAUSED).", func() { Example("ENABLED") })
	Attribute("ad_group_status", String, "The ad group's status the pre-write read observed (ENABLED or PAUSED). A PAUSED ad group serves no ad, whatever the ad's own status.", func() { Example("ENABLED") })
	Attribute("outcome", String, "APPLIED — Google confirmed the change. ALREADY_IN_STATE — the pre-write read showed the ad already at the requested status, so NOTHING WAS SENT. (A write whose outcome is unknown is never a 200: it is a 503 saying the change is unconfirmed.)", func() {
		Enum("APPLIED", "ALREADY_IN_STATE")
		Example("APPLIED")
	})
	Attribute("other_enabled_ads_in_ad_group", Int, "How many OTHER ads of the same ad group Google reported ENABLED before the change.", func() { Example(1) })
	Attribute("ad_group_left_without_active_ad", Boolean, "True when, after this change, the ad group has no ad that is ENABLED on Google or, while the campaign is PAUSED, that its next resume would enable: it serves nothing. Always false on a resume.", func() { Example(false) })
	Attribute("warning", String, "A sentence for the operator when ad_group_left_without_active_ad is true; absent otherwise.")
	Attribute("deliberately_paused", Boolean, "This service's record after the call: true when the campaign row now holds a DELIBERATE pause of this ad, so toggle-campaign-status ACTIVE leaves it PAUSED; false after a confirmed resume.", func() { Example(true) })
	Attribute("etag", String, "ETag header value: the campaign row's version after this call. It CHANGES when the call records or clears the deliberate pause; otherwise it is UNCHANGED.")
	Required("campaign_id", "ad_group_id", "ad_id", "requested_status", "outcome", "other_enabled_ads_in_ad_group", "ad_group_left_without_active_ad", "deliberately_paused")
})

// googleAdIDAttr declares a Google ad group or ad id path attribute. Interpolated into the
// adGroupAds resource name, so the Pattern is the transport's half of the shape guard the
// dispatcher repeats.
func googleAdIDAttr(name, desc string) {
	Attribute(name, String, desc+": digits, at most 19.", func() {
		Pattern(`^[0-9]+$`)
		MaxLength(19)
		Example("150000000001")
	})
}

const googleAdErrorsDoc = "Google Ads only: any other platform is **400**. **409** when the campaign is not provisioned, its " +
	"recorded Google id cannot address a request, it does not record the customer it was created under (re-dispatch), or " +
	"it belongs to a different customer than the project's connection; an unusable connection or one with no ad account " +
	"is 409. **404** with no connection, or when Google holds no campaign with this id. **500** when the LF system " +
	"connection is missing or unusable or credentials cannot be decrypted. **503** when Google could not be read."

// googleAdStatusMethods declares the read and the lever inside the briefs Service.
func googleAdStatusMethods() {
	Method("list-google-ads", func() {
		Description("List a Google Ads campaign's ADS (C17, #1021): each ad's id, type and status, its ad group's id, name and " +
			"status, and whether this service holds a deliberate pause of it (deliberately_paused) or of its ad group " +
			"(ad_group_deliberately_paused, #1111). One campaign read and one ad_group_ad read; " +
			"nothing is written, so there is no feature flag. The ETag is the campaign row's, for toggle-google-ad-status and toggle-google-ad-group-status. " +
			googleAdErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(GoogleCampaignAds)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-ads")
			Header("bearer_token:Authorization")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
		})
	})

	Method("toggle-google-ad-status", func() {
		Description("Pause or resume ONE ad of a Google Ads campaign (C17 step 1, G31, #1021), the Google counterpart of " +
			"toggle-linkedin-creative-status. Refused with 400 before anything else unless the deployment sets " +
			"GOOGLE_ADS_AD_STATUS_ENABLED to exactly \"true\". A MUTATION on a live paid campaign, guarded like " +
			"toggle-campaign-status: If-Match carries the campaign row's ETag (428 when missing, 412 when stale) and the " +
			"campaign's write lock is held for the call. The campaign must be in a toggleable state (409 while provisioning " +
			"or needing reconciliation; a 'created_degraded' campaign may still be PAUSED here, never ACTIVATED) and must " +
			"have been created by this service (409 for an adopted campaign or one with no recorded budget: its ads are " +
			"changed in Google Ads). The campaign and its ads are then READ: a REMOVED or Performance Max campaign (which " +
			"has no ads) is 409, the ad must be listed under the named ad group of this campaign (409 otherwise), and a " +
			"REMOVED ad or ad group is 409 — all before anything is written. When the read shows the requested status " +
			"already, NOTHING is sent and the outcome is ALREADY_IN_STATE. Otherwise ONE adGroupAds:mutate of the ad's " +
			"status is sent: 200 APPLIED when Google confirms it; Google's definite refusal or a failed read is 503 saying " +
			"nothing was changed; a write whose outcome is unknown is 503 saying the change is UNCONFIRMED and the " +
			"campaign's write lock is held for a cooldown. The 200 says whether the ad group is left with no active ad " +
			"(ad_group_left_without_active_ad, with a warning sentence); pausing the last active ad is allowed, not refused. " +
			"A DELIBERATE PAUSE SURVIVES A CAMPAIGN PAUSE/RESUME: a pause is recorded on the campaign row BEFORE it is sent " +
			"(withdrawn if Google definitely refused it; kept after an UNCONFIRMED outcome), toggle-campaign-status ACTIVE " +
			"then leaves the ad PAUSED, and only a CONFIRMED resume here clears the record. After any 503 or 409 re-read " +
			"list-google-ads (deliberately_paused, fresh ETag) and repeat this call. " + googleAdErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			googleAdIDAttr("ad_group_id", "The ad's Google ad group id")
			googleAdIDAttr("ad_id", "The Google ad id")
			ifMatchAttr()
			Attribute("status", String, "Desired status: ACTIVE (Google ENABLED) or PAUSED", func() { Enum("ACTIVE", "PAUSED") })
			Required("project_id", "brief_id", "campaign_id", "ad_group_id", "ad_id", "status")
		})
		Result(GoogleAdStatusChange)
		commonBriefErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-ad-groups/{ad_group_id}/ads/{ad_id}/status")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})
}
