// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Results by channel read (get-campaign-results-by-channel, #1026): Google brief item C12b. Kept in
// its own file and declared by resultsByChannelMethod() (called from the briefs Service in
// brief.go), as the search terms read is.

// channelResultRowExample is a possible row, shared by the row type's example and the envelope's
// so the two cannot disagree.
var channelResultRowExample = map[string]any{
	"network": "YOUTUBE", "label": "YouTube", "impressions": 12000, "clicks": 140,
	"cost_micros": 96500000, "conversions": 3.5,
}

// ChannelResultRow is one network's delivery over the window.
var ChannelResultRow = Type("channel-result-row", func() {
	Attribute("network", String, "Google's network (segments.ad_network_type) as sent: SEARCH, SEARCH_PARTNERS, CONTENT, YOUTUBE, DISCOVER, GMAIL, MAPS, GOOGLE_TV, MIXED, GOOGLE_OWNED_CHANNELS (historical), UNKNOWN or UNSPECIFIED at v26. An open set: a value Google adds later passes through unchanged.", func() {
		Example("YOUTUBE")
	})
	Attribute("label", String, "A readable name for `network` (CONTENT is Display, MIXED is Cross-network). The `network` value itself when this service does not know it.", func() {
		Example("YouTube")
	})
	Attribute("impressions", Int64, "Impressions on this network over the window", func() { Example(12000) })
	Attribute("clicks", Int64, "Clicks on this network over the window", func() { Example(140) })
	Attribute("cost_micros", Int64, "Cost on this network over the window in micro-units of the Google Ads customer's own currency, named by `currency`", func() { Example(96500000) })
	Attribute("conversions", Float64, "Google's conversions on this network over the window. Fractional under data-driven attribution.", func() { Example(3.5) })
	Required("network", "label", "impressions", "clicks", "cost_micros", "conversions")
	Example(channelResultRowExample)
})

// CampaignResultsByChannel is the read's envelope.
var CampaignResultsByChannel = Type("campaign-results-by-channel", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id that was read", func() { Example("21345678901") })
	Attribute("platform", String, "The campaign's platform", func() {
		Enum("google-ads")
		Example("google-ads")
	})
	Attribute("campaign_type", String, "The campaign's type as Google holds it (campaign.advertising_channel_type)", func() {
		Enum("PERFORMANCE_MAX", "DEMAND_GEN")
		Example("PERFORMANCE_MAX")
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
	Attribute("currency", String, "ISO 4217 currency of `cost_micros`, the Google Ads customer's own (customer.currency_code). ABSENT when Google did not name one on every row, including when there are no rows.", func() {
		Pattern(`^[A-Z]{3}$`)
		Example("USD")
	})
	Attribute("read_at", String, "When Google was read (RFC 3339, UTC)", func() {
		Format(FormatDateTime)
		Example("2026-12-19T10:00:00Z")
	})
	Attribute("channels", ArrayOf(ChannelResultRow), "One row per network Google reported for the campaign in the window, by impressions descending. A network with no delivery is absent (Google returns no row for it). Empty when the campaign delivered nothing in the window.", func() {
		// Explicit, because Goa's fabricated example repeats the row, and the same network twice
		// is a response this read refuses.
		Example([]map[string]any{channelResultRowExample})
	})
	Required("campaign_id", "platform_campaign_id", "platform", "campaign_type", "days", "window_start", "window_end", "read_at", "channels")
	Example(map[string]any{
		"campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff", "platform_campaign_id": "21345678901",
		"platform": "google-ads", "campaign_type": "PERFORMANCE_MAX", "days": 30,
		"window_start": "2026-11-20", "window_end": "2026-12-19", "currency": "USD",
		"read_at": "2026-12-19T10:00:00Z", "channels": []map[string]any{channelResultRowExample},
	})
})

// resultsByChannelMethod declares get-campaign-results-by-channel inside the briefs Service.
func resultsByChannelMethod() {
	Method("get-campaign-results-by-channel", func() {
		Description("Read the RESULTS BY CHANNEL of one Google Ads Performance Max or Demand Gen campaign (#1026): " +
			"per Google network (segments.ad_network_type: Search, Search partners, Display, YouTube, Discover, " +
			"Gmail, Maps, Google TV, Cross-network and so on) its impressions, clicks, cost and conversions, over the " +
			"same trailing `days` window as the account monitor (UTC days, today included). After a check that " +
			"Google still holds the campaign ENABLED or PAUSED and reads its type, one GAQL query on `campaign` " +
			"segmented by segments.ad_network_type and filtered on the campaign's Google id. Every returned row must " +
			"name this campaign, because the Google Ads customer is shared across foundations. A pure read: nothing " +
			"is persisted and nothing but the reads is sent to Google, so there is no feature flag. " +
			"**400** for a campaign on any other platform, or one Google holds as a type other than Performance Max " +
			"or Demand Gen. **409** when the campaign is not provisioned, does not record the customer it was created " +
			"under (re-dispatch), belongs to a different customer than the project's connection, or the connection " +
			"has no ad account selected or is not usable. **404** with no connection, or when Google holds no ENABLED " +
			"or PAUSED campaign with this id. **500** when the LF system connection is missing or unusable or " +
			"credentials cannot be decrypted. **503** when Google could not be read or its answer could not be " +
			"trusted (a campaign with no type, a row for another campaign, the same network twice, more than 50 " +
			"rows, or an unreadable or negative metric).")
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
		Result(CampaignResultsByChannel)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/results-by-channel")
			Header("bearer_token:Authorization")
			Param("days")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}
