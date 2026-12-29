// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// MetaLeadAnswer is one answer of a lead (#1210).
var MetaLeadAnswer = Type("meta-lead-answer", func() {
	Attribute("name", String, "The form's field name", func() { Example("email") })
	Attribute("values", ArrayOf(String), "What the person answered, as Meta holds it. Personal data.", func() { Example([]string{"person@example.com"}) })
	Required("name", "values")
})

// MetaLeadConsent is one consent box of the form's disclaimer.
var MetaLeadConsent = Type("meta-lead-consent", func() {
	Attribute("key", String, "The box's key in the form", func() { Example("optional_1") })
	Attribute("checked", Boolean, "Whether the person ticked it", func() { Example(true) })
	Required("key", "checked")
})

// MetaLead is one submitted Instant Form.
var MetaLead = Type("meta-lead", func() {
	Attribute("id", String, "The lead's Meta id", func() { Example("120211601088930006") })
	Attribute("created_at", String, "When the person sent it (RFC3339, UTC)", func() { Format(FormatDateTime) })
	Attribute("ad_id", String, "The Meta ad it came from", func() { Example("120210000000000999") })
	Attribute("form_id", String, "The Instant Form it was sent with. Absent when Meta does not say.", func() { Example("1234567890") })
	Attribute("answers", ArrayOf(MetaLeadAnswer), "The answers, in Meta's order")
	Attribute("consents", ArrayOf(MetaLeadConsent), "The form's consent boxes and whether each was ticked. Empty when Meta reports none. Contact people only for what they agreed to.")
	Required("id", "created_at", "ad_id", "answers", "consents")
})

// MetaLeads is the leads of one campaign.
var MetaLeads = Type("meta-leads", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "The Meta campaign id the leads belong to", func() { Example("120210000000000777") })
	Attribute("leads", ArrayOf(MetaLead), "Every lead in the range, ad by ad in Meta's order. Empty when there is none.")
	Attribute("read_at", String, "When Meta was read (RFC3339, UTC)", func() { Format(FormatDateTime) })
	Attribute("cache_control", String, "Cache-Control header value: always no-store.", func() { Example("no-store") })
	Required("campaign_id", "platform_campaign_id", "leads", "read_at", "cache_control")
})

// metaLeadMethods declares list-meta-leads inside the briefs service.
func metaLeadMethods() {
	Method("list-meta-leads", func() {
		Description("Read the leads people sent through the Instant Forms of one Meta campaign's ads, live (#1210). PERSONAL DATA: " +
			"it requires global_marketing_ops of {project_id}, checked in the service on top of the route's campaign_manager (403, or 503 when the check cannot be made). " +
			"No lead is stored, only their number is logged, and who asked is recorded before Meta is called (503 when it cannot be). The response is sent with Cache-Control no-store: do not cache it. " +
			"Refused with 400 unless the deployment sets META_LEADS_ENABLED to exactly \"true\" (off by default: no lead has been read through this service). " +
			"Upstream: GET /{campaign_id}/ads, archived ads included, each of which must be this campaign's in the connected ad account, then GET /{ad_id}/leads for each. " +
			"The form's own list is not used, because one form can serve many campaigns. The leads of a deleted ad cannot be read this way, and test leads, which belong to no ad, are not returned. " +
			"All or nothing: more than 2000 leads in the range is 409, as is a campaign with more than 200 ads or 20000 leads in all. Never a partial list. " +
			"The campaign must record its ad account and that account must be the connection's (409). Any platform but Meta is 400. " +
			"The Meta connection needs Meta's leads_retrieval permission; without it the read fails with 503. " +
			"No Meta connection is 404, an unusable one is 409, and a problem with the LF system connection or this service is 500.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Attribute("created_from", String, "Only leads sent at or after this time (RFC3339). Omitted, from the first.", func() {
				Format(FormatDateTime)
				Example("2027-01-01T00:00:00Z")
			})
			Attribute("created_before", String, "Only leads sent before this time (RFC3339). Omitted, up to now.", func() {
				Format(FormatDateTime)
				Example("2027-02-01T00:00:00Z")
			})
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(MetaLeads)
		commonBriefErrors()
		Error("Forbidden", ForbiddenError, "The caller lacks global_marketing_ops")
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/meta-leads")
			Header("bearer_token:Authorization")
			Param("created_from")
			Param("created_before")
			Response(StatusOK, func() { Header("cache_control:Cache-Control") })
			briefErrorResponses()
			Response("Forbidden", StatusForbidden)
		})
	})
}
