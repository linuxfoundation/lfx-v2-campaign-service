// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Google Ads Performance Max search theme read and change (get-google-search-themes,
// update-google-search-themes, C20 / G33, #1076). Kept in its own file and declared by
// googleSearchThemesMethods() (called from the briefs Service in brief.go), as the location change
// is.

// GoogleSearchThemeAssetGroup is one Performance Max asset group and its search themes.
var GoogleSearchThemeAssetGroup = Type("google-search-theme-asset-group", func() {
	Attribute("asset_group_id", String, "Google's asset group id", func() { Example("6543210987") })
	Attribute("asset_group_name", String, "The asset group's name", func() { Example("KubeCon EU 2027") })
	Attribute("status", String, "The asset group's status: ENABLED or PAUSED (REMOVED groups are not listed).", func() { Example("ENABLED") })
	Attribute("search_themes", ArrayOf(String), "The search themes, sorted. After a change it is the group read again.", func() {
		Example([]string{"cloud native", "kubecon"})
	})
	Attribute("audience_signals", Int, "How many audience signals the group holds. Never changed here.", func() { Example(1) })
	Required("asset_group_id", "asset_group_name", "status", "search_themes", "audience_signals")
})

// GoogleSearchThemes is a Performance Max campaign's asset groups and their search themes.
var GoogleSearchThemes = Type("google-search-themes", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id", func() { Example("21345678901") })
	Attribute("channel_type", String, "Google's advertising_channel_type: PERFORMANCE_MAX.", func() { Example("PERFORMANCE_MAX") })
	Attribute("editable", Boolean, "Whether update-google-search-themes accepts this campaign: false when it was not created by this service or is removed.", func() { Example(true) })
	Attribute("max_search_themes", Int, "The most search themes one asset group may hold.", func() { Example(50) })
	Attribute("asset_groups", ArrayOf(GoogleSearchThemeAssetGroup), "The campaign's asset groups that are not REMOVED, sorted by id.")
	Required("campaign_id", "platform_campaign_id", "channel_type", "editable", "max_search_themes", "asset_groups")
})

// GoogleSearchThemesChange is one asset group after a search theme change.
var GoogleSearchThemesChange = Type("google-search-themes-change", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id", func() { Example("21345678901") })
	Attribute("asset_group", GoogleSearchThemeAssetGroup, "The asset group as read again after the change (or as read, when nothing changed).")
	Attribute("added", Int, "How many search themes were created. 0 when nothing changed.", func() { Example(1) })
	Attribute("removed", Int, "How many search themes were removed. 0 when nothing changed.", func() { Example(1) })
	Required("campaign_id", "platform_campaign_id", "asset_group", "added", "removed")
})

// googleSearchThemesErrorsDoc is the error contract the read and the change share.
const googleSearchThemesErrorsDoc = "Google Ads only: a campaign on any other platform is **400**. **409** when the campaign is not " +
	"provisioned, is not Performance Max, its recorded Google id cannot address a request, it does not record the customer " +
	"it was created under (re-dispatch), it belongs to a different customer than the project's connection, or the " +
	"connection has no ad account selected or is not usable. **404** with no connection, or when Google holds no campaign " +
	"with this id. **500** when the LF system connection is missing or unusable or credentials cannot be decrypted. " +
	"**503** when Google could not be read or its answer could not be trusted."

// googleSearchThemesMethods declares the read and the change inside the briefs Service.
func googleSearchThemesMethods() {
	Method("get-google-search-themes", func() {
		Description("Read a Google Ads Performance Max campaign's SEARCH THEMES (C20 / G33, #1076): every asset group " +
			"that is not REMOVED, with its search themes and how many audience signals it holds, and whether " +
			"update-google-search-themes accepts the campaign. Three GAQL reads; nothing is persisted and nothing is " +
			"written, so there is no feature flag. " + googleSearchThemesErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(GoogleSearchThemes)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-search-themes")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("update-google-search-themes", func() {
		Description("Set ONE asset group's SEARCH THEMES on a live Google Ads Performance Max campaign (C20 / G33, " +
			"#1076). search_themes is the full new list; [] over raw HTTP, or clear_search_themes true, removes every " +
			"theme. Themes follow the create path (googleAdsConfig.performanceMaxSearchThemes): trimmed, not empty, at " +
			"most 80 characters, no theme twice (ignoring case), at most 50 per asset group. A theme is kept only when " +
			"its text is unchanged. The group's current themes are read, and what to remove and what to create are " +
			"sent in ONE atomic assetGroupSignals:mutate (removes first). The audience signal and every asset are left " +
			"as they are. A group already holding exactly the themes asked for is answered with no write; otherwise " +
			"the group is read again after the write and that read is returned. Nothing is persisted on the campaign " +
			"row. " +
			"**400** for a request fault: a theme that breaks the rules, a non-numeric asset group id, Google's " +
			"definite refusal, or while GOOGLE_ADS_PMAX_SEARCH_THEMES_UPDATE_ENABLED is not \"true\" (before Google is " +
			"contacted). **404** also when the campaign has no asset group with this id that is not REMOVED. **409** " +
			"also when the campaign was not created by this service, is REMOVED in Google Ads, or Google did not " +
			"report its status or channel; nothing was changed. Also **409** while another write to the campaign is " +
			"in progress (retry). **503** when the change is unconfirmed, including when the read after the write " +
			"does not show it: read the search themes again before retrying. " + googleSearchThemesErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Attribute("asset_group_id", String, "Google's asset group id, from get-google-search-themes", func() {
				Pattern(`^[0-9]+$`)
				MaxLength(20)
				Example("6543210987")
			})
			Attribute("search_themes", ArrayOf(String, func() { MinLength(1); MaxLength(80) }), "The full list of search themes for the asset group, each 1 to 80 characters.", func() {
				MaxLength(50)
				Example([]string{"kubecon", "cloud native"})
			})
			Attribute("clear_search_themes", Boolean, "True to remove every search theme. Use it rather than an empty search_themes from a generated client, which drops an empty list. Refused (400) together with a non-empty search_themes.", func() {
				Default(false)
				Example(false)
			})
			Required("project_id", "brief_id", "campaign_id", "asset_group_id")
		})
		Result(GoogleSearchThemesChange)
		commonBriefErrors()
		HTTP(func() {
			PUT("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-asset-groups/{asset_group_id}/search-themes")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}
