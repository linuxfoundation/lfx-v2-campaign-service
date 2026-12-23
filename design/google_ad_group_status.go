// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Google Ads per-ad-group pause/resume (toggle-google-ad-group-status; C17, G31, #1111). Kept in
// its own file and declared by googleAdGroupStatusMethods() (called from the briefs Service in
// brief.go), as the per-ad lever is. The ad groups are listed by list-google-ads.

// GoogleAdGroupStatusChange is the outcome of toggle-google-ad-group-status.
var GoogleAdGroupStatusChange = Type("google-ad-group-status-change", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("ad_group_id", String, "The ad group id whose status was addressed", func() { Example("150000000001") })
	Attribute("requested_status", String, "The status requested", func() {
		Enum("ACTIVE", "PAUSED")
		Example("PAUSED")
	})
	Attribute("previous_status", String, "The ad group's status the pre-write read observed, in Google's vocabulary (ENABLED or PAUSED).", func() { Example("ENABLED") })
	Attribute("outcome", String, "APPLIED — Google confirmed the change and a re-read shows it. ALREADY_IN_STATE — the pre-write read showed the ad group already at the requested status, so NOTHING WAS SENT. (A write whose outcome is unknown is never a 200: it is a 503 saying the change is unconfirmed.)", func() {
		Enum("APPLIED", "ALREADY_IN_STATE")
		Example("APPLIED")
	})
	Attribute("enabled_ads_in_ad_group", Int, "How many ads of this ad group Google reported ENABLED before the change. A resumed group with none serves nothing.", func() { Example(2) })
	Attribute("other_enabled_ad_groups", Int, "How many OTHER ad groups of the campaign Google reported ENABLED before the change.", func() { Example(1) })
	Attribute("campaign_left_without_active_ad_group", Boolean, "True when, after this pause, the campaign has no other ad group that is ENABLED on Google or, while the campaign is PAUSED, that its next resume would enable: it serves nothing. Always false on a resume.", func() { Example(false) })
	Attribute("warning", String, "A sentence for the operator when the campaign is left without an active ad group, or a resumed ad group has no enabled ad; absent otherwise.")
	Attribute("deliberately_paused", Boolean, "This service's record after the call: true when the campaign row now holds a DELIBERATE pause of this ad group, so toggle-campaign-status ACTIVE leaves it PAUSED; false after a confirmed resume.", func() { Example(true) })
	Attribute("etag", String, "ETag header value: the campaign row's version after this call. It CHANGES when the call records or clears the deliberate pause; otherwise it is UNCHANGED.")
	Required("campaign_id", "ad_group_id", "requested_status", "outcome", "enabled_ads_in_ad_group", "other_enabled_ad_groups", "campaign_left_without_active_ad_group", "deliberately_paused")
})

// googleAdGroupStatusMethods declares the lever inside the briefs Service.
func googleAdGroupStatusMethods() {
	Method("toggle-google-ad-group-status", func() {
		Description("Pause or resume ONE ad group of a Google Ads campaign (C17, G31, #1111); its ads are not touched. Refused " +
			"with 400 before anything else unless the deployment sets GOOGLE_ADS_AD_GROUP_STATUS_ENABLED to exactly \"true\". " +
			"Guarded like toggle-google-ad-status: If-Match carries the campaign row's ETag (428 when missing, 412 when stale), " +
			"the campaign's write lock is held through the read, the change and the re-read, the campaign must be toggleable " +
			"(a 'created_degraded' one may be PAUSED here, never resumed) and created by this service (409 otherwise). The " +
			"campaign, its ads and its ad groups are READ first: a REMOVED or Performance Max campaign is 409, the ad group " +
			"must be under this campaign (409 otherwise) and a REMOVED ad group is 409. When the read shows the requested " +
			"status already, NOTHING is sent (ALREADY_IN_STATE). A RESUME then passes the campaign resume's activation gates " +
			"(409 otherwise, nothing changed): the row must record the campaign's ad groups, a Display or Demand Gen campaign " +
			"must have location targeting, and a Search ad group must hold an ENABLED keyword. Then ONE adGroups:mutate of the " +
			"group's status is sent and the group re-read: 200 APPLIED when the re-read shows it; Google's definite refusal is " +
			"503 saying nothing was changed; a lost answer, or a re-read that fails or disagrees, is 503 saying the change is " +
			"UNCONFIRMED, and the write lock is held for a cooldown. The 200 says whether the campaign is left with no active " +
			"ad group (campaign_left_without_active_ad_group, with a warning). A DELIBERATE PAUSE SURVIVES A CAMPAIGN " +
			"PAUSE/RESUME: it is recorded on the campaign row before it is sent (withdrawn if Google definitely refused it, kept " +
			"after an UNCONFIRMED outcome), toggle-campaign-status ACTIVE leaves the group PAUSED (while enabling its ads beneath it, " +
			"so they serve once the group is resumed), and only a CONFIRMED resume here clears it. After any 503 or 409 re-read list-google-ads (ad_group_deliberately_paused, fresh ETag) and repeat " +
			"this call. " + googleAdErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			googleAdIDAttr("ad_group_id", "The Google ad group id")
			ifMatchAttr()
			Attribute("status", String, "Desired status: ACTIVE (Google ENABLED) or PAUSED", func() { Enum("ACTIVE", "PAUSED") })
			Required("project_id", "brief_id", "campaign_id", "ad_group_id", "status")
		})
		Result(GoogleAdGroupStatusChange)
		commonBriefErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-ad-groups/{ad_group_id}/status")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})
}
