// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Results per asset read (get-campaign-asset-results, #1034): Google brief item C22, gap G23. Kept
// in its own file and declared by assetResultsMethod() (called from the briefs Service in
// brief.go), as the results by channel read is. Ad Strength stays get-campaign-ad-strength's.

// assetResultRowExample is a possible row, shared by the row type's example and the envelope's so
// the two cannot disagree.
var assetResultRowExample = map[string]any{
	"asset_id": "301234567", "asset_type": "TEXT", "field_type": "HEADLINE", "text": "KubeCon + CloudNativeCon 2027",
	"ad_group_id": "176216228", "ad_id": "712345678901", "performance_label": "GOOD", "enabled": true,
	"impressions": 3100, "clicks": 88, "cost_micros": 42100000, "conversions": 4.5,
}

// AssetResultRow is one asset's delivery in one slot over the window: in one ad for Search and
// Demand Gen, in one asset group for Performance Max.
var AssetResultRow = Type("asset-result-row", func() {
	Attribute("asset_id", String, "Google's asset id", func() {
		Pattern(`^[1-9][0-9]{0,18}$`)
		Example("301234567")
	})
	Attribute("asset_type", String, "Google's AssetType as sent (TEXT, IMAGE, YOUTUBE_VIDEO, ...). An open set.", func() { Example("TEXT") })
	Attribute("field_type", String, "The slot the asset serves in, Google's AssetFieldType as sent (HEADLINE, DESCRIPTION, LONG_HEADLINE, MARKETING_IMAGE, LOGO, YOUTUBE_VIDEO, BUSINESS_NAME, ...). An open set.", func() { Example("HEADLINE") })
	Attribute("text", String, "The text of a text asset. ABSENT for other assets.", func() { Example("KubeCon + CloudNativeCon 2027") })
	Attribute("name", String, "The asset's name. ABSENT when Google returned none.", func() { Example("Hero image") })
	Attribute("image_url", String, "The full-size URL of an image asset. ABSENT for other assets.", func() { Example("https://tpc.googlesyndication.com/simgad/123") })
	Attribute("youtube_video_id", String, "The video id of a YouTube video asset. ABSENT for other assets.", func() { Example("dQw4w9WgXcQ") })
	Attribute("ad_group_id", String, "Google's id of the ad group. ABSENT on Performance Max rows (named in `missing_fields`).", func() {
		Pattern(`^[1-9][0-9]{0,18}$`)
		Example("176216228")
	})
	Attribute("ad_id", String, "Google's id of the ad the asset serves in. ABSENT on Performance Max rows.", func() {
		Pattern(`^[1-9][0-9]{0,18}$`)
		Example("712345678901")
	})
	Attribute("asset_group_id", String, "Google's id of the Performance Max asset group. ABSENT on Search and Demand Gen rows.", func() {
		Pattern(`^[1-9][0-9]{0,18}$`)
		Example("6512345678")
	})
	Attribute("performance_label", String, "Google's performance label for the asset in this ad (BEST, GOOD, LOW, LEARNING, PENDING, NOT_APPLICABLE, UNKNOWN, UNSPECIFIED; an open set). ABSENT on Performance Max rows: asset_group_asset has none at v26.", func() { Example("GOOD") })
	Attribute("pinned_field", String, "Where the asset is pinned (Google's ServedAssetFieldType, e.g. HEADLINE_1). ABSENT when it is not pinned, and on Performance Max rows.", func() { Example("HEADLINE_1") })
	Attribute("enabled", Boolean, "Whether the asset is enabled in this ad. ABSENT on Performance Max rows (see `status`).", func() { Example(true) })
	Attribute("status", String, "The asset's status in the asset group (ENABLED, PAUSED, ...). Performance Max only.", func() { Example("ENABLED") })
	Attribute("impressions", Int64, "Impressions over the window", func() { Example(3100) })
	Attribute("clicks", Int64, "Clicks over the window", func() { Example(88) })
	Attribute("cost_micros", Int64, "Cost over the window in micro-units of the customer's currency, named by `currency`", func() { Example(42100000) })
	Attribute("conversions", Float64, "Google's conversions over the window. Fractional under data-driven attribution.", func() { Example(4.5) })
	Required("asset_id", "asset_type", "field_type", "impressions", "clicks", "cost_micros", "conversions")
	Example(assetResultRowExample)
})

// CampaignAssetResults is the read's envelope.
var CampaignAssetResults = Type("campaign-asset-results", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id that was read", func() { Example("21345678901") })
	Attribute("platform", String, "The campaign's platform", func() {
		Enum("google-ads")
		Example("google-ads")
	})
	Attribute("campaign_type", String, "The campaign's type as Google holds it (campaign.advertising_channel_type)", func() {
		Enum("SEARCH", "DEMAND_GEN", "PERFORMANCE_MAX")
		Example("SEARCH")
	})
	Attribute("source", String, "The Google view read: ad_group_ad_asset_view (Search, Demand Gen; one row per ad, asset and slot) or asset_group_asset (Performance Max; one row per asset group, asset and slot).", func() {
		Enum("ad_group_ad_asset_view", "asset_group_asset")
		Example("ad_group_ad_asset_view")
	})
	Attribute("missing_fields", ArrayOf(String), "Row fields `source` does not report, so they are absent from every row rather than zero or false. [asset_group_id, status] for ad_group_ad_asset_view; [ad_group_id, ad_id, performance_label, pinned_field, enabled] for asset_group_asset.", func() {
		Example([]string{"asset_group_id", "status"})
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
	Attribute("currency", String, "ISO 4217 currency of `cost_micros`, the customer's own (customer.currency_code). ABSENT when Google did not name one on every row, including when there are no rows.", func() {
		Pattern(`^[A-Z]{3}$`)
		Example("USD")
	})
	Attribute("read_at", String, "When Google was read (RFC 3339, UTC)", func() {
		Format(FormatDateTime)
		Example("2026-12-19T10:00:00Z")
	})
	Attribute("assets", ArrayOf(AssetResultRow), "The campaign's assets with activity in the window, by impressions descending; at most 200. Empty when nothing served.", func() {
		// Explicit, because Goa's fabricated example repeats the row, and the same asset twice in
		// one slot is a response this read refuses.
		Example([]map[string]any{assetResultRowExample})
	})
	Attribute("truncated", Boolean, "True when the campaign had more than 200 rows in the window; `assets` holds the 200 with the most impressions.", func() { Example(false) })
	Required("campaign_id", "platform_campaign_id", "platform", "campaign_type", "source", "missing_fields", "days", "window_start", "window_end", "read_at", "assets", "truncated")
	Example(map[string]any{
		"campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff", "platform_campaign_id": "21345678901",
		"platform": "google-ads", "campaign_type": "SEARCH", "source": "ad_group_ad_asset_view",
		"missing_fields": []string{"asset_group_id", "status"}, "days": 30, "window_start": "2026-11-20",
		"window_end": "2026-12-19", "currency": "USD", "read_at": "2026-12-19T10:00:00Z",
		"assets": []map[string]any{assetResultRowExample}, "truncated": false,
	})
})

// assetResultsMethod declares get-campaign-asset-results inside the briefs Service.
func assetResultsMethod() {
	Method("get-campaign-asset-results", func() {
		Description("Read the RESULTS PER ASSET of one Google Ads Search, Demand Gen or Performance Max campaign (#1034, C22): " +
			"each headline, description, image, logo and video with its slot, impressions, clicks, cost and conversions over " +
			"the same trailing `days` window as the account monitor (UTC days, today included). Search and Demand Gen are read " +
			"from ad_group_ad_asset_view (per ad, with Google's performance label, pin and enabled flag); Performance Max from " +
			"asset_group_asset (per asset group, with its status; no performance label, ad or pin, which `missing_fields` " +
			"names). Ad Strength is get-campaign-ad-strength's. Every returned row must name this campaign, because the " +
			"Google Ads customer is shared across foundations. A pure read: nothing is persisted and nothing but the reads is " +
			"sent to Google, so there is no feature flag. " +
			"**400** for a campaign on any other platform, a Display campaign (Google does not report responsive display ads " +
			"per asset) or another type. **409** when the campaign is not provisioned, does not record the customer it was " +
			"created under (re-dispatch), belongs to a different customer than the project's connection, or the connection has " +
			"no ad account selected or is not usable. **404** with no connection, or when Google holds no ENABLED or PAUSED " +
			"campaign with this id. **500** when the LF system connection is missing or unusable or credentials cannot be " +
			"decrypted. **503** when Google could not be read or its answer could not be trusted (a campaign with no type, a row " +
			"for another campaign, a row without canonical ids, the same asset twice in one slot, or an unreadable or negative metric).")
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
		Result(CampaignAssetResults)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/asset-results")
			Header("bearer_token:Authorization")
			Param("days")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}
