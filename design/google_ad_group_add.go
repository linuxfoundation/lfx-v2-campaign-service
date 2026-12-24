// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Add an ad group to a live Google Ads Search campaign (add-google-ad-group; C17 step 3, G31,
// #1116). Declared by googleAdGroupAddMethods() from the briefs Service in brief.go. The group
// goes live through toggle-google-ad-group-status.

// GoogleAdGroupKeywordInput is one keyword of an added ad group.
var GoogleAdGroupKeywordInput = Type("google-ad-group-keyword-input", func() {
	Attribute("text", String, "The keyword text, checked by the Search create's keyword rules (Google's length and word limits). The same text twice under one match type, ignoring case and surrounding spaces, is 400.", func() {
		MinLength(1)
		MaxLength(200)
		Example("kubernetes security training")
	})
	Attribute("match_type", String, "Exact, Phrase or Broad.", func() {
		negativeKeywordMatchTypeEnum()
		Example("Phrase")
	})
	Required("text", "match_type")
})

// GoogleSearchAdInput is one responsive search ad of an added ad group.
var GoogleSearchAdInput = Type("google-search-ad-input", func() {
	Attribute("headlines", ArrayOf(String), "3 to 15 headlines, each at most 30 characters (CJK and full-width count double). Nothing is padded: fewer than 3 usable headlines is 400.", func() {
		MinLength(3)
		MaxLength(15)
		Example([]string{"Kubernetes Security Training", "Hands-on Labs", "Register Today"})
	})
	Attribute("descriptions", ArrayOf(String), "2 to 4 descriptions, each at most 90 characters. Nothing is padded: fewer than 2 usable descriptions is 400.", func() {
		MinLength(2)
		MaxLength(4)
		Example([]string{"Two days of labs with project maintainers.", "Seats are limited. Book yours now."})
	})
	Attribute("path1", String, "Optional display path after the final URL's domain, at most 15 characters.", func() { MaxLength(15) })
	Attribute("path2", String, "Optional second display path, at most 15 characters; only with path1.", func() { MaxLength(15) })
	Required("headlines", "descriptions")
})

// GoogleAdGroupAdded is the outcome of add-google-ad-group.
var GoogleAdGroupAdded = Type("google-ad-group-added", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("ad_group_id", String, "The new ad group's Google id", func() { Example("150000000002") })
	Attribute("name", String, "The ad group's name as sent", func() { Example("Security") })
	Attribute("status", String, "The new ad group's status: always PAUSED. Resume it with toggle-google-ad-group-status.", func() {
		Enum("PAUSED")
		Example("PAUSED")
	})
	Attribute("ad_ids", ArrayOf(String), "The new responsive search ads' ids, ENABLED inside the paused group", func() { Example([]string{"700000000001"}) })
	Attribute("keyword_count", Int, "How many keywords were created", func() { Example(3) })
	Attribute("final_url", String, "The final URL the new ads carry, copied from the campaign's existing responsive search ads", func() { Example("https://events.example.org/kubecon/?utm_source=google") })
	Attribute("steps", ArrayOf(String), "The create's step lines, as the campaign create reports them")
	Attribute("deliberately_paused", Boolean, "Always true: the new group is on the campaign's deliberate-pause record, so toggle-campaign-status ACTIVE leaves it PAUSED until it is resumed with toggle-google-ad-group-status.", func() { Example(true) })
	Attribute("etag", String, "ETag header value: the campaign row's version after the group was recorded on it.")
	Required("campaign_id", "ad_group_id", "name", "status", "ad_ids", "keyword_count", "final_url", "steps", "deliberately_paused")
})

// googleAdGroupAddMethods declares the lever inside the briefs Service.
func googleAdGroupAddMethods() {
	Method("add-google-ad-group", func() {
		Description("Add ONE ad group to a live Google Ads SEARCH campaign this service created (C17 step 3, G31, #1116): the group " +
			"is created PAUSED, with its keywords and 1-3 responsive search ads (ENABLED inside the paused group), by the campaign " +
			"create's own cascade and rules. It goes live through toggle-google-ad-group-status, whose activation gates apply. " +
			"Refused with 400 before anything else unless the deployment sets GOOGLE_ADS_AD_GROUP_ADD_ENABLED to exactly \"true\". " +
			"If-Match carries the campaign row's ETag (428 when missing, 412 when stale) and the campaign's write lock is held " +
			"through the reads, the create and the row update. The campaign must be toggleable and created by this service, and " +
			"its row must record its ad groups as a list (409 otherwise). The name, bid, keywords and ads are checked by the " +
			"create's rules (400). The campaign is READ first: it must exist and not be REMOVED (404) and be a SEARCH campaign " +
			"(409: Display and Demand Gen ad groups are not added here yet); no ad group that is not REMOVED may have the same " +
			"name ignoring case, the campaign may have at most 19 such groups, a cpc_bid needs a Manual CPC campaign, the row's " +
			"ad groups may not carry demographic exclusions or targeting (an added group would not inherit them), and its responsive search ads must carry exactly " +
			"one final URL, which the new ads copy (409 otherwise). Then the ad group, its ads and its keywords are created, each " +
			"request sent once, and the group is recorded on the campaign row — in its ad group list and on its deliberate-pause " +
			"record, so a campaign resume leaves it PAUSED. Google's definite refusal of the ad group is 400, nothing created. A " +
			"lost answer, or a group created without every ad and keyword confirmed, is 503: what was confirmed is recorded, the " +
			"write lock is held for a cooldown, and the group must be checked in Google Ads before retrying. " + googleAdErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			ifMatchAttr()
			Attribute("name", String, "The ad group's name (its theme label), at most 255 characters, distinct within the campaign ignoring case", func() {
				MinLength(1)
				MaxLength(255)
				Example("Security")
			})
			Attribute("cpc_bid", Float64, "Optional max CPC for the group in whole units of the ad account's currency; 0 or absent sends none. Only on a Manual CPC campaign; otherwise 409", func() {
				Minimum(0)
				Maximum(100000)
				Example(1.5)
			})
			Attribute("keywords", ArrayOf(GoogleAdGroupKeywordInput), "1 to 60 keywords", func() {
				MinLength(1)
				MaxLength(60)
			})
			Attribute("ads", ArrayOf(GoogleSearchAdInput), "1 to 3 responsive search ads", func() {
				MinLength(1)
				MaxLength(3)
			})
			Required("project_id", "brief_id", "campaign_id", "name", "keywords", "ads")
		})
		Result(GoogleAdGroupAdded)
		commonBriefErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-ad-groups")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Body(func() {
				Attribute("name")
				Attribute("cpc_bid")
				Attribute("keywords")
				Attribute("ads")
				Required("name", "keywords", "ads")
			})
			Response(StatusCreated, func() { Header("etag:ETag") })
			briefErrorResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})
}
