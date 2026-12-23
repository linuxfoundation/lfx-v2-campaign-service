// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Conversions by conversion action read (get-campaign-conversions-by-action, #952): Google row G20.
// Kept in its own file and declared by conversionsByActionMethod() (called from the briefs Service
// in brief.go), as the search terms read is.

// conversionActionRowExample is a possible row, shared by the row type's example and the
// envelope's so the two cannot disagree.
var conversionActionRowExample = map[string]any{
	"conversion_action_id": "987654321", "conversion_action_name": "KubeCon registration",
	"conversions": 12.5, "all_conversions": 14.0, "conversions_value": 1250.0,
}

// ConversionActionRow is one conversion action's results over the window.
var ConversionActionRow = Type("conversion-action-row", func() {
	Attribute("conversion_action_id", String, "Google's id of the conversion action (segments.conversion_action), the tail of customers/<customer>/conversionActions/<id>.", func() {
		Pattern(`^[1-9][0-9]{0,18}$`)
		Example("987654321")
	})
	Attribute("conversion_action_name", String, "The conversion action's name (segments.conversion_action_name), as Google reported it. ABSENT when Google returned none.", func() {
		Example("KubeCon registration")
	})
	Attribute("conversions", Float64, "metrics.conversions for this action over the window: the conversions Google counts toward bidding. Fractional under data-driven attribution.", func() { Example(12.5) })
	Attribute("all_conversions", Float64, "metrics.all_conversions for this action: every conversion, including ones not counted in `conversions`.", func() { Example(14.0) })
	Attribute("conversions_value", Float64, "metrics.conversions_value for this action, in the Google Ads customer's own currency, named by `currency`.", func() { Example(1250.0) })
	Required("conversion_action_id", "conversions", "all_conversions", "conversions_value")
	Example(conversionActionRowExample)
})

// CampaignConversionsByAction is the read's envelope.
var CampaignConversionsByAction = Type("campaign-conversions-by-action", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id that was read", func() { Example("21345678901") })
	Attribute("platform", String, "The campaign's platform", func() {
		Enum("google-ads")
		Example("google-ads")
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
	Attribute("currency", String, "ISO 4217 currency of `conversions_value`, the Google Ads customer's own (customer.currency_code). ABSENT when Google did not name one on every row, including when there are no rows.", func() {
		Pattern(`^[A-Z]{3}$`)
		Example("USD")
	})
	Attribute("read_at", String, "When Google was read (RFC 3339, UTC)", func() {
		Format(FormatDateTime)
		Example("2026-12-19T10:00:00Z")
	})
	Attribute("view_through_conversions", Int64, "metrics.view_through_conversions for the whole campaign over the window. Campaign-level only: Google cannot segment view-through conversions by conversion action.", func() { Example(3) })
	Attribute("actions", ArrayOf(ConversionActionRow), "Every conversion action Google reported for the campaign in the window, by conversions, then all conversions, both descending, then id; at most 100. An action with nothing to report is ABSENT (Google omits it).", func() {
		Example([]map[string]any{conversionActionRowExample})
	})
	Attribute("truncated", Boolean, "True when the campaign had more than 100 conversion actions in the window; `actions` holds the first 100 by conversions.", func() { Example(false) })
	Required("campaign_id", "platform_campaign_id", "platform", "days", "window_start", "window_end", "read_at", "view_through_conversions", "actions", "truncated")
	Example(map[string]any{
		"campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff", "platform_campaign_id": "21345678901",
		"platform": "google-ads", "days": 30, "window_start": "2026-11-20", "window_end": "2026-12-19",
		"currency": "USD", "read_at": "2026-12-19T10:00:00Z", "view_through_conversions": 3,
		"actions": []map[string]any{conversionActionRowExample}, "truncated": false,
	})
})

// conversionsByActionMethod declares get-campaign-conversions-by-action inside the briefs Service.
func conversionsByActionMethod() {
	Method("get-campaign-conversions-by-action", func() {
		Description("Read the CONVERSIONS BY CONVERSION ACTION of one Google Ads campaign (#952, row G20): per " +
			"conversion action its id and name, conversions, all conversions and conversion value, plus the " +
			"campaign's view-through conversions (Google cannot segment those by action, so they are campaign-level), " +
			"over the same trailing `days` window as the account monitor (UTC days, today included). After a check " +
			"that Google still holds the campaign ENABLED or PAUSED, one GAQL query on `campaign` segmented by " +
			"segments.conversion_action and one unsegmented query for view-through conversions, both filtered on the " +
			"campaign's Google id. Every returned row must name this campaign, because the Google Ads customer is " +
			"shared across foundations. A pure read: nothing is persisted and nothing but the reads is sent to " +
			"Google, so there is no feature flag. " +
			"Google Ads only: a campaign on any other platform is **400**. **409** when the campaign is not " +
			"provisioned, does not record the customer it was created under (re-dispatch), belongs to a different " +
			"customer than the project's connection, or the connection has no ad account selected or is not usable. " +
			"**404** with no connection, or when Google holds no ENABLED or PAUSED campaign with this id. **500** " +
			"when the LF system connection is missing or unusable or credentials cannot be decrypted. **503** when " +
			"Google could not be read or its answer could not be trusted (a row for another campaign, a row " +
			"missing a canonical conversion action, the same action twice, more than one view-through row, or an " +
			"unreadable or negative metric).")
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
		Result(CampaignConversionsByAction)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/conversions-by-action")
			Header("bearer_token:Authorization")
			Param("days")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}
