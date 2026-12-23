// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Google Ads sitelink, callout and structured snippet read and change
// (get-/update-google-campaign-assets, C19 / G32, #1069). Kept in its own file and declared by
// googleCampaignAssetsMethods() (called from the briefs Service in brief.go), as the location
// change is.

// GoogleSitelinkInput is one sitelink in a change.
var GoogleSitelinkInput = Type("google-sitelink-input", func() {
	Attribute("text", String, "Link text, at most 25 characters, unique on the campaign (case ignored).", func() { MaxLength(100); Example("Agenda") })
	Attribute("description1", String, "First description line, at most 35 characters. Both lines or neither.", func() { MaxLength(200); Example("See every session") })
	Attribute("description2", String, "Second description line, at most 35 characters.", func() { MaxLength(200); Example("Plan your days") })
	Attribute("final_url", String, "Destination URL, at most 2084 bytes once tagged (the create path's limit, so a URL read back fits). Tagged with the campaign's UTM parameters as at create; a utm_campaign, utm_term or utm_content already on it is kept as written.", func() {
		MaxLength(2084)
		Example("https://events.linuxfoundation.org/kubecon/program/schedule/")
	})
	Required("text", "final_url")
})

// GoogleStructuredSnippetInput is one structured snippet in a change.
var GoogleStructuredSnippetInput = Type("google-structured-snippet-input", func() {
	Attribute("header", String, "One of Google's predefined headers for the campaign's language (Brands, Topics, ...). One snippet per header.", func() { MaxLength(100); Example("Topics") })
	Attribute("values", ArrayOf(String, func() { MaxLength(100) }), "3 to 10 distinct values, each at most 25 characters.", func() {
		MaxLength(10)
		Example([]string{"Kubernetes", "Observability", "Security"})
	})
	Required("header", "values")
})

// GoogleSitelink is one sitelink as Google reports it.
var GoogleSitelink = Type("google-sitelink", func() {
	Attribute("asset_id", String, "Google's asset id", func() { Example("123456789") })
	Attribute("text", String, "Link text", func() { Example("Agenda") })
	Attribute("description1", String, "First description line; empty when none", func() { Example("See every session") })
	Attribute("description2", String, "Second description line; empty when none", func() { Example("Plan your days") })
	Attribute("final_url", String, "Destination URL, as tagged", func() { Example("https://events.linuxfoundation.org/kubecon/?utm_source=google") })
	Attribute("status", String, "The link's status (ENABLED, PAUSED)", func() { Example("ENABLED") })
	Required("asset_id", "text", "description1", "description2", "final_url", "status")
})

// GoogleCallout is one callout as Google reports it.
var GoogleCallout = Type("google-callout", func() {
	Attribute("asset_id", String, "Google's asset id", func() { Example("123456790") })
	Attribute("text", String, "Callout text", func() { Example("Free Wi-Fi") })
	Attribute("status", String, "The link's status (ENABLED, PAUSED)", func() { Example("ENABLED") })
	Required("asset_id", "text", "status")
})

// GoogleStructuredSnippet is one structured snippet as Google reports it.
var GoogleStructuredSnippet = Type("google-structured-snippet", func() {
	Attribute("asset_id", String, "Google's asset id", func() { Example("123456791") })
	Attribute("header", String, "Snippet header", func() { Example("Topics") })
	Attribute("values", ArrayOf(String), "Snippet values", func() { Example([]string{"Kubernetes", "Observability", "Security"}) })
	Attribute("status", String, "The link's status (ENABLED, PAUSED)", func() { Example("ENABLED") })
	Required("asset_id", "header", "values", "status")
})

// GoogleCampaignAssets is a Google Ads campaign's campaign-level sitelinks, callouts and
// structured snippets.
var GoogleCampaignAssets = Type("google-campaign-assets", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id", func() { Example("21345678901") })
	Attribute("channel_type", String, "Google's advertising_channel_type (SEARCH, DEMAND_GEN, PERFORMANCE_MAX, ...).", func() { Example("SEARCH") })
	Attribute("sitelinks", ArrayOf(GoogleSitelink), "The advertiser's campaign-level sitelinks. After a change, the campaign read again.")
	Attribute("callouts", ArrayOf(GoogleCallout), "The advertiser's campaign-level callouts.")
	Attribute("structured_snippets", ArrayOf(GoogleStructuredSnippet), "The advertiser's campaign-level structured snippets.")
	Attribute("automatic_links", Int, "How many links of these types Google created itself. They are listed nowhere here and never changed.", func() { Example(0) })
	Attribute("editable", Boolean, "Whether update-google-campaign-assets accepts this campaign for at least one type.", func() { Example(true) })
	Attribute("editable_types", ArrayOf(String), "The types the change accepts on this campaign: Search and Performance Max take sitelinks, callouts and structured_snippets, Demand Gen sitelinks only. A type holding a paused link is left out. Empty when not editable (adopted, removed, or another channel).", func() {
		Example([]string{"callouts", "sitelinks", "structured_snippets"})
	})
	Attribute("added", Int, "On a change, how many links were created. 0 on a read and when nothing changed.", func() { Example(1) })
	Attribute("removed", Int, "On a change, how many links were removed. 0 on a read and when nothing changed.", func() { Example(1) })
	Required("campaign_id", "platform_campaign_id", "channel_type", "sitelinks", "callouts", "structured_snippets",
		"automatic_links", "editable", "editable_types", "added", "removed")
})

// googleCampaignAssetsErrorsDoc is the error contract the read and the change share.
const googleCampaignAssetsErrorsDoc = "Google Ads only: a campaign on any other platform is **400**. **409** when the campaign is not " +
	"provisioned, its recorded Google id cannot address a request, it does not record the customer it was created under " +
	"(re-dispatch), it belongs to a different customer than the project's connection, or the connection has no ad account " +
	"selected or is not usable. **404** with no connection, or when Google holds no campaign with this id. **500** when " +
	"the LF system connection is missing or unusable or credentials cannot be decrypted. **503** when Google could not be " +
	"read or its answer could not be trusted."

// googleCampaignAssetsMethods declares the read and the change inside the briefs Service.
func googleCampaignAssetsMethods() {
	Method("get-google-campaign-assets", func() {
		Description("Read a Google Ads campaign's campaign-level SITELINKS, CALLOUTS and STRUCTURED SNIPPETS (C19 / G32, #1069), " +
			"and which of them update-google-campaign-assets accepts. Two GAQL reads; nothing is persisted and nothing is " +
			"written, so there is no feature flag. " + googleCampaignAssetsErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(GoogleCampaignAssets)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-campaign-assets")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("update-google-campaign-assets", func() {
		Description("Set a live Google Ads campaign's campaign-level SITELINKS, CALLOUTS and/or STRUCTURED SNIPPETS (C19 / G32, " +
			"#1069). Each of sitelinks, callouts and structured_snippets, when sent, is the full new list of that type; a type " +
			"left out (or null) is kept as it is; a type named in clear has every link removed (use it rather than an empty " +
			"list from a generated client, which drops one). At least one type must be named. The full new list of each type " +
			"follows the create path (googleAdsConfig.sitelinks, callouts, structuredSnippets): at most 20 sitelinks and 20 " +
			"callouts and 10 snippets, the text limits, no duplicates, and the channel's types (Search and Performance Max all " +
			"three, Demand Gen sitelinks only). Google treats this content as fixed, so a changed entry is a new asset and link " +
			"and the old link's removal, all in ONE atomic googleAds:mutate with the new links first. Unchanged entries are " +
			"kept; links Google created itself are never removed. A campaign already holding exactly what was asked is " +
			"answered with no write; otherwise the links are read again after the write and that read is returned. Nothing " +
			"is persisted on the campaign row. " +
			"**400** for a request fault: a type this channel does not take, a list or entry the create path refuses, a type " +
			"both sent and cleared, nothing named, Google's definite refusal, or while GOOGLE_ADS_ASSET_UPDATE_ENABLED is not " +
			"\"true\" (before Google is contacted). **409** also when the campaign was not created by this service, is " +
			"REMOVED in Google Ads, is a channel that takes none of these types, holds a paused link of a type being changed, " +
			"or Google did not report its status or channel; nothing was changed. Also **409** while another write to the " +
			"campaign is in progress (retry). **503** when the change is unconfirmed, including when the read after the " +
			"write does not show it: read the assets again before retrying. " + googleCampaignAssetsErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Attribute("sitelinks", ArrayOf(GoogleSitelinkInput), "The full new list of sitelinks. Leave it out to keep them.", func() { MaxLength(20) })
			Attribute("callouts", ArrayOf(String, func() { MaxLength(100) }), "The full new list of callouts, each at most 25 characters. Leave it out to keep them.", func() {
				MaxLength(20)
				Example([]string{"Free Wi-Fi", "Hands-on labs"})
			})
			Attribute("structured_snippets", ArrayOf(GoogleStructuredSnippetInput), "The full new list of structured snippets. Leave it out to keep them.", func() { MaxLength(10) })
			Attribute("clear", ArrayOf(String, func() { Enum("sitelinks", "callouts", "structured_snippets") }), "Types to remove every link of. Refused (400) for a type also sent with entries.", func() {
				MaxLength(3)
				Example([]string{"callouts"})
			})
			Required("project_id", "brief_id", "campaign_id")
			// A whole request the change accepts: distinct sitelink texts and snippet headers,
			// and nothing both sent and cleared.
			Example(map[string]any{
				"project_id":  "cncf",
				"brief_id":    "6f9619ff-8b86-d011-b42d-00c04fc964ff",
				"campaign_id": "7c9e6679-7425-40de-944b-e07fc1f90ae7",
				"sitelinks": []map[string]any{
					{"text": "Agenda", "description1": "See every session", "description2": "Plan your days",
						"final_url": "https://events.linuxfoundation.org/kubecon/program/schedule/"},
					{"text": "Venue", "final_url": "https://events.linuxfoundation.org/kubecon/venue/"},
				},
				"callouts":            []string{"Free Wi-Fi", "Hands-on labs"},
				"structured_snippets": []map[string]any{{"header": "Topics", "values": []string{"Kubernetes", "Observability", "Security"}}},
				"clear":               []string{},
			})
		})
		Result(GoogleCampaignAssets)
		commonBriefErrors()
		HTTP(func() {
			PUT("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-campaign-assets")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}
