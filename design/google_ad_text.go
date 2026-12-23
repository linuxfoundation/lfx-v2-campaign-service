// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Google Ads per-ad text read and change (get-google-ad-text, update-google-ad-text; C17 step 2,
// G31, #1101). Kept in its own file and declared by googleAdTextMethods() (called from the briefs
// Service in brief.go), as the ad status lever is.

// GoogleAdTextLine is one headline or description of a Google ad.
var GoogleAdTextLine = Type("google-ad-text-line", func() {
	Attribute("text", String, "The line's text, trimmed. Widths are Google's display widths, where a double-width character counts twice.", func() {
		MaxLength(200)
		Example("KubeCon + CloudNativeCon")
	})
	Attribute("pinned_field", String, "Responsive search ads only: the position this line is fixed to. Absent means unpinned. Refused (400) on any other ad type.", func() {
		Enum("HEADLINE_1", "HEADLINE_2", "HEADLINE_3", "DESCRIPTION_1", "DESCRIPTION_2")
		Example("HEADLINE_1")
	})
	Required("text")
})

// GoogleAdText is the result of get-google-ad-text and update-google-ad-text.
var GoogleAdText = Type("google-ad-text", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id", func() { Example("21345678901") })
	Attribute("ad_group_id", String, "Google's ad group id", func() { Example("150000000001") })
	Attribute("ad_id", String, "Google's ad id. A text change keeps it.", func() { Example("700000000001") })
	Attribute("ad_type", String, "Google's ad type, verbatim", func() { Example("RESPONSIVE_SEARCH_AD") })
	Attribute("status", String, "The ad's status as Google reports it (ENABLED, PAUSED, REMOVED)", func() { Example("ENABLED") })
	Attribute("ad_group_status", String, "The ad group's status as Google reports it", func() { Example("ENABLED") })
	Attribute("editable", Boolean, "Whether update-google-ad-text accepts this ad: the campaign was created here and is not removed, the ad and its ad group are not removed, and the ad is a responsive search, responsive display or Demand Gen image ad.", func() { Example(true) })
	Attribute("editable_fields", ArrayOf(String), "The request fields this ad's type takes: headlines, descriptions and path1, path2 on a responsive search ad; headlines, long_headline, descriptions and business_name on a responsive display ad; headlines, descriptions and business_name on a Demand Gen image ad. Empty for any other type.")
	Attribute("headlines", ArrayOf(GoogleAdTextLine), "The ad's headlines, in Google's order (short headlines on a responsive display ad)")
	Attribute("descriptions", ArrayOf(GoogleAdTextLine), "The ad's descriptions, in Google's order")
	Attribute("long_headline", String, "Responsive display ads only: the long headline")
	Attribute("business_name", String, "Responsive display and Demand Gen image ads only: the business name")
	Attribute("path1", String, "Responsive search ads only: the first display path segment")
	Attribute("path2", String, "Responsive search ads only: the second display path segment")
	Attribute("updated_fields", ArrayOf(String), "update-google-ad-text only: the request fields that were sent to Google. Empty when the ad already read as asked and NOTHING was sent.")
	Attribute("warning", String, "update-google-ad-text only, when something was sent: Google reviews the changed text again before it serves.")
	Required("campaign_id", "platform_campaign_id", "ad_group_id", "ad_id", "ad_type", "status", "ad_group_status", "editable",
		"editable_fields", "headlines", "descriptions", "updated_fields")
})

const googleAdTextErrorsDoc = "Google Ads only: a campaign on any other platform is **400**. **409** when the campaign is not " +
	"provisioned, its recorded Google id cannot address a request, it does not record the customer it was created under " +
	"(re-dispatch), it belongs to a different customer than the project's connection, the connection has no ad account " +
	"selected or is not usable, or Google lists no such ad under the named ad group of this campaign. **404** with no " +
	"connection, or when Google holds no campaign with this id. **500** when the LF system connection is missing or " +
	"unusable or credentials cannot be decrypted. **503** when Google could not be read or its answer could not be trusted."

// googleAdTextPath is the read's and the change's path.
const googleAdTextPath = "/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-ad-groups/{ad_group_id}/ads/{ad_id}/text"

// googleAdTextMethods declares the read and the change inside the briefs Service.
func googleAdTextMethods() {
	Method("get-google-ad-text", func() {
		Description("Read ONE Google ad's TEXT (C17 step 2, G31, #1101): its type, status, headlines, descriptions, and long " +
			"headline, business name or display paths where its type has them, and whether update-google-ad-text accepts it. " +
			"Two GAQL reads; nothing is written, so there is no feature flag. " + googleAdTextErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			googleAdIDAttr("ad_group_id", "The ad's Google ad group id")
			googleAdIDAttr("ad_id", "The Google ad id")
			Required("project_id", "brief_id", "campaign_id", "ad_group_id", "ad_id")
		})
		Result(GoogleAdText)
		commonBriefErrors()
		HTTP(func() {
			GET(googleAdTextPath)
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("update-google-ad-text", func() {
		Description("Change ONE live Google ad's TEXT in place (C17 step 2, G31, #1101). The ad keeps its id, status and " +
			"images; Google reviews the changed text again. Responsive search ads (headlines with optional pins, " +
			"descriptions, path1, path2), responsive display ads (headlines, long_headline, descriptions, business_name) and " +
			"Demand Gen image ads (headlines, descriptions, business_name). Google cannot update text, image, expanded " +
			"dynamic search or Gmail ads in place, and this service creates none of them; they and every other type are " +
			"refused (409). A field left out is unchanged; a list sent is the full new list (send a line's pinned_field again " +
			"to keep its pin); an empty path1 or path2 clears it. The create path's rules apply to what is sent: counts and " +
			"display widths per type, no duplicate line, the pin fill rule, no path2 without path1, and Google's Display " +
			"editorial rules. The ad is read; an ad already reading as asked is answered with no write (updated_fields " +
			"empty); otherwise ONE ads:mutate update whose updateMask names only the changed fields is sent, then the ad is " +
			"read again and that read is returned. Nothing is persisted on the campaign row. **400** for a request fault: no " +
			"field sent, a field the ad's type does not take, text that breaks the rules, Google's definite refusal, or while " +
			"GOOGLE_ADS_AD_TEXT_UPDATE_ENABLED is not \"true\" (before Google is contacted). **409** also when the campaign " +
			"was not created by this service or is REMOVED, or the ad or its ad group is REMOVED, or the ad is of a type " +
			"this service does not edit; nothing was changed. Also **409** while another write to the campaign is in " +
			"progress (retry). **503** when the change is unconfirmed, including when the read after the write does not " +
			"show it: read the ad again before retrying. " + googleAdTextErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			googleAdIDAttr("ad_group_id", "The ad's Google ad group id")
			googleAdIDAttr("ad_id", "The Google ad id")
			Attribute("headlines", ArrayOf(GoogleAdTextLine), "The full new list of headlines (short headlines on a responsive display ad).", func() {
				MaxLength(15)
			})
			Attribute("descriptions", ArrayOf(GoogleAdTextLine), "The full new list of descriptions.", func() {
				MaxLength(5)
			})
			Attribute("long_headline", String, "Responsive display ads only: the new long headline.", func() { MaxLength(200) })
			Attribute("business_name", String, "Responsive display and Demand Gen image ads only: the new business name.", func() { MaxLength(200) })
			Attribute("path1", String, "Responsive search ads only: the new first display path; empty clears it.", func() { MaxLength(200) })
			Attribute("path2", String, "Responsive search ads only: the new second display path; empty clears it.", func() { MaxLength(200) })
			Required("project_id", "brief_id", "campaign_id", "ad_group_id", "ad_id")
		})
		Result(GoogleAdText)
		commonBriefErrors()
		HTTP(func() {
			PUT(googleAdTextPath)
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}
