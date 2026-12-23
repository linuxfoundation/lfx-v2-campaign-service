// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Per-conversion-rule read (get-campaign-conversion-performance, #938): LinkedIn row L17. Kept in
// its own file and declared by conversionPerformanceMethod() (called from the briefs Service in
// brief.go), as the per-creative read (#917) is.

// conversionRulePerformanceRowExample is a possible row, shared by the row type's example and the
// envelope's so the two cannot disagree.
var conversionRulePerformanceRowExample = map[string]any{
	"rule_id": "104004", "rule_name": "KubeCon registration", "conversions": 14,
	"post_click_conversions": 11, "post_view_conversions": 3, "conversion_value": 2100.0,
}

// ConversionRulePerformanceRow is one conversion rule's results over the window.
var ConversionRulePerformanceRow = Type("conversion-rule-performance-row", func() {
	Attribute("rule_id", String, "LinkedIn's numeric conversion rule id, the tail of urn:lla:llaPartnerConversion:<id> — the id linkedInConfig.conversions and the conversion-rule picker name.", func() {
		Pattern(`^[1-9][0-9]{0,18}$`)
		Example("104004")
	})
	Attribute("rule_name", String, "The rule's name on the ad account. ABSENT when the account's conversion rules could not be read, or the rule is not among them; a failed name read never fails the read.", func() {
		Example("KubeCon registration")
	})
	Attribute("conversions", Int64, "LinkedIn's externalWebsiteConversions for this rule over the window: post-click and post-view together. ABSENT when LinkedIn did not report it: not measured, never 0.", func() { Example(14) })
	Attribute("post_click_conversions", Int64, "externalWebsitePostClickConversions. ABSENT when LinkedIn did not report it.", func() { Example(11) })
	Attribute("post_view_conversions", Int64, "externalWebsitePostViewConversions. ABSENT when LinkedIn did not report it.", func() { Example(3) })
	Attribute("conversion_value", Float64, "conversionValueInLocalCurrency, in the ad account's own currency (named by `currency`). ABSENT when LinkedIn did not report it or it would not parse: not measured, never 0.", func() { Example(2100.0) })
	Required("rule_id")
	Example(conversionRulePerformanceRowExample)
})

// CampaignConversionPerformance is the read's envelope.
var CampaignConversionPerformance = Type("campaign-conversion-performance", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "LinkedIn's campaign id that was read", func() { Example("312345678") })
	Attribute("platform", String, "The campaign's platform", func() {
		Enum("linkedin-ads")
		Example("linkedin-ads")
	})
	Attribute("days", Int, "The trailing days read, as requested; with start_date/end_date, the number of days in that range", func() { Example(30) })
	Attribute("window_start", String, "First UTC day of the window, inclusive (the requested start_date when one was given)", func() {
		Format(FormatDate)
		Example("2026-11-20")
	})
	Attribute("window_end", String, "Last UTC day of the window, inclusive: today, or the requested end_date", func() {
		Format(FormatDate)
		Example("2026-12-19")
	})
	Attribute("currency", String, "ISO 4217 currency of `conversion_value`, the ad account's own. ABSENT when it could not be read; a failed currency read never fails the rules.", func() {
		Pattern(`^[A-Z]{3}$`)
		Example("USD")
	})
	Attribute("read_at", String, "When LinkedIn was read (RFC 3339, UTC)", func() {
		Format(FormatDateTime)
		Example("2026-12-19T10:00:00Z")
	})
	Attribute("conversion_rules", ArrayOf(ConversionRulePerformanceRow), "Every conversion rule LinkedIn reported for the campaign in the window, by conversions (an unreported count last), then value, both descending, then rule id. A rule with nothing to report is ABSENT (LinkedIn omits it), so read a rule associated with the campaign but missing here as no conversions.")
	Required("campaign_id", "platform_campaign_id", "platform", "days", "window_start", "window_end", "read_at", "conversion_rules")
	Example(map[string]any{
		"campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff", "platform_campaign_id": "312345678",
		"platform": "linkedin-ads", "days": 30, "window_start": "2026-11-20", "window_end": "2026-12-19",
		"currency": "USD", "read_at": "2026-12-19T10:00:00Z",
		"conversion_rules": []map[string]any{conversionRulePerformanceRowExample},
	})
})

// conversionPerformanceMethod declares get-campaign-conversion-performance inside the briefs Service.
func conversionPerformanceMethod() {
	Method("get-campaign-conversion-performance", func() {
		Description("Read a LinkedIn campaign's conversions PER CONVERSION RULE (#938): conversions, post-click and " +
			"post-view conversions and conversion value for each rule, with the rule's name, over the same trailing `days` " +
			"window as the account monitor (UTC days, today included), or the UTC days start_date..end_date when both are given (#984; at most 6 months back), live from LinkedIn's Ad Analytics API with one " +
			"pivot=CONVERSION request filtered by this campaign and its ad account. Rule names come from one best-effort " +
			"read of the ad account's conversion rules and the currency from the ad account; neither failing fails the read. " +
			"A pure read: nothing is persisted and nothing but the reads is sent to LinkedIn, so it has no feature flag. " +
			"LinkedIn only: a campaign on any other platform is **400**. **409** when the campaign is not " +
			"provisioned, does not record the ad account it was created under, belongs to another ad account than " +
			"the connection, or the connection has no ad account selected or is not usable. **404** when the " +
			"project has no connection for the channel. **500** when the LF system connection is missing or " +
			"unusable or credentials cannot be decrypted. **503** when LinkedIn could not be read or its answer " +
			"could not be trusted (a repeated key, an element naming no conversion rule, more than one, or one twice, " +
			"a count that is not a whole non-negative number, a next page, or 15,000 elements).")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// No Default(), for get-campaign-creative-performance's reason: the service applies it.
			Attribute("days", Int, "Trailing days to read (7-90), the account monitor's `days`. Defaults to 30 when omitted. With start_date/end_date, leave it out; days, which stays 7-90, is accepted there only when it equals the range's length (400 otherwise).", func() {
				Minimum(monitorDaysMin)
				Maximum(monitorDaysMax)
				Example(30)
			})
			linkedInReadRangeAttrs()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(CampaignConversionPerformance)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/conversion-performance")
			Header("bearer_token:Authorization")
			Param("days")
			Param("start_date")
			Param("end_date")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}
