// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Placements read (get-campaign-placements, #1028): Google brief item C21, gap G22. Kept in its own
// file and declared by placementsMethod() (called from the briefs Service in brief.go), as the
// results by channel read is.

// placementRowExample is a possible row, shared by the row type's example and the envelope's so
// the two cannot disagree.
var placementRowExample = map[string]any{
	"placement": "example.com", "placement_type": "WEBSITE", "display_name": "example.com",
	"target_url": "https://example.com", "ad_group_id": "176216228", "impressions": 5200,
	"clicks": 41, "cost_micros": 18300000, "conversions": 1.5,
}

// PlacementRow is one placement's delivery over the window: in one ad group for Display and
// Demand Gen, in the whole campaign for Performance Max.
var PlacementRow = Type("placement-row", func() {
	Attribute("placement", String, "Google's placement as reported: a site, an app id, a YouTube video or channel id.", func() {
		Example("example.com")
	})
	Attribute("placement_type", String, "Google's PlacementType as sent: WEBSITE, MOBILE_APPLICATION, YOUTUBE_VIDEO, YOUTUBE_CHANNEL, MOBILE_APP_CATEGORY, GOOGLE_PRODUCTS, UNKNOWN or UNSPECIFIED at v26. An open set: a value Google adds later passes through unchanged.", func() {
		Example("WEBSITE")
	})
	Attribute("display_name", String, "Google's display name of the placement. ABSENT when Google returned none.", func() { Example("example.com") })
	Attribute("target_url", String, "The placement's URL as Google reports it. ABSENT when Google returned none.", func() { Example("https://example.com") })
	Attribute("ad_group_id", String, "Google's id of the ad group the placement served in; a placement in two ad groups is two rows. ABSENT on Performance Max rows (named in the envelope's `missing_fields`).", func() {
		Pattern(`^[1-9][0-9]{0,18}$`)
		Example("176216228")
	})
	Attribute("impressions", Int64, "Impressions on this placement over the window", func() { Example(5200) })
	Attribute("clicks", Int64, "Clicks over the window. ABSENT on Performance Max rows: performance_max_placement_view reports impressions only.", func() { Example(41) })
	Attribute("cost_micros", Int64, "Cost over the window in micro-units of the customer's currency, named by `currency`. ABSENT on Performance Max rows.", func() { Example(18300000) })
	Attribute("conversions", Float64, "Google's conversions over the window, fractional under data-driven attribution. ABSENT on Performance Max rows.", func() { Example(1.5) })
	Required("placement", "placement_type", "impressions")
	Example(placementRowExample)
})

// CampaignPlacements is the read's envelope.
var CampaignPlacements = Type("campaign-placements", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id that was read", func() { Example("21345678901") })
	Attribute("platform", String, "The campaign's platform", func() {
		Enum("google-ads")
		Example("google-ads")
	})
	Attribute("campaign_type", String, "The campaign's type as Google holds it (campaign.advertising_channel_type)", func() {
		Enum("DISPLAY", "DEMAND_GEN", "PERFORMANCE_MAX")
		Example("DISPLAY")
	})
	Attribute("source", String, "The Google view read: detail_placement_view (Display, Demand Gen; one row per ad group and placement) or performance_max_placement_view (Performance Max; one row per placement, impressions only).", func() {
		Enum("detail_placement_view", "performance_max_placement_view")
		Example("detail_placement_view")
	})
	Attribute("missing_fields", ArrayOf(String), "Row fields `source` does not report, so they are absent from every row rather than zero. Empty for detail_placement_view; [ad_group_id, clicks, cost_micros, conversions] for performance_max_placement_view.", func() {
		Example([]string{})
	})
	Attribute("days", Int, "The trailing days read, as requested", func() { Example(30) })
	Attribute("window_start", String, "First UTC day of the window, inclusive", func() {
		Format(FormatDate)
		Example("2026-11-20")
	})
	Attribute("window_end", String, "Last UTC day of the window (today), inclusive", func() {
		Format(FormatDate)
		Example("2026-12-19")
	})
	Attribute("currency", String, "ISO 4217 currency of `cost_micros`, the customer's own (customer.currency_code). ABSENT when Google did not name one on every row, when there are no rows, and always for Performance Max (no cost).", func() {
		Pattern(`^[A-Z]{3}$`)
		Example("USD")
	})
	Attribute("read_at", String, "When Google was read (RFC 3339, UTC)", func() {
		Format(FormatDateTime)
		Example("2026-12-19T10:00:00Z")
	})
	Attribute("placements", ArrayOf(PlacementRow), "The campaign's placements with impressions in the window, by impressions descending; at most 200. Empty when nothing served in the window.", func() {
		// Explicit, because Goa's fabricated example repeats the row, and the same placement
		// twice in one ad group is a response this read refuses.
		Example([]map[string]any{placementRowExample})
	})
	Attribute("truncated", Boolean, "True when the campaign had more than 200 placements in the window; `placements` holds the 200 with the most impressions.", func() { Example(false) })
	Required("campaign_id", "platform_campaign_id", "platform", "campaign_type", "source", "missing_fields", "days", "window_start", "window_end", "read_at", "placements", "truncated")
	Example(map[string]any{
		"campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff", "platform_campaign_id": "21345678901",
		"platform": "google-ads", "campaign_type": "DISPLAY", "source": "detail_placement_view",
		"missing_fields": []string{}, "days": 30, "window_start": "2026-11-20", "window_end": "2026-12-19",
		"currency": "USD", "read_at": "2026-12-19T10:00:00Z",
		"placements": []map[string]any{placementRowExample}, "truncated": false,
	})
})

// placementsMethod declares get-campaign-placements inside the briefs Service.
func placementsMethod() {
	Method("get-campaign-placements", func() {
		Description("Read the PLACEMENTS of one Google Ads Display, Demand Gen or Performance Max campaign (#1028, C21): " +
			"where its ads were shown (sites, apps, YouTube videos and channels), over the same trailing `days` window as " +
			"the account monitor (UTC days, today included). After a check that Google still holds the campaign ENABLED " +
			"or PAUSED and reads its type, one GAQL query on detail_placement_view (Display, Demand Gen: per ad group, " +
			"with impressions, clicks, cost and conversions) or performance_max_placement_view (Performance Max: " +
			"impressions only, which `missing_fields` names), filtered on the campaign's Google id. Every returned row " +
			"must name this campaign, because the Google Ads customer is shared across foundations. A pure read: nothing " +
			"is persisted and nothing but the reads is sent to Google, so there is no feature flag. " +
			"**400** for a campaign on any other platform, or one Google holds as another type. **409** when the campaign " +
			"is not provisioned, does not record the customer it was created under (re-dispatch), belongs to a different " +
			"customer than the project's connection, or the connection has no ad account selected or is not usable. " +
			"**404** with no connection, or when Google holds no ENABLED or PAUSED campaign with this id. **500** when the " +
			"LF system connection is missing or unusable or credentials cannot be decrypted. **503** when Google could not " +
			"be read or its answer could not be trusted (a campaign with no type, a row for another campaign, a row with " +
			"no placement or no canonical ad group id, the same placement twice in one ad group, or an unreadable or " +
			"negative metric).")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// No Default(), for the reason creativePerformanceMethod gives: the service applies it.
			Attribute("days", Int, "Trailing days to read (7-90), the account monitor's `days`. Defaults to 30 when omitted.", func() {
				Minimum(monitorDaysMin)
				Maximum(monitorDaysMax)
				Example(30)
			})
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(CampaignPlacements)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/placements")
			Header("bearer_token:Authorization")
			Param("days")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}
