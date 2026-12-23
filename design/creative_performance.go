// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Per-creative performance read (get-campaign-creative-performance, #917): LinkedIn row L16. Kept in
// its own file and declared by creativePerformanceMethod() (called from the briefs Service in
// brief.go), so the contract lives in one place and brief.go gains one line.

// creativePerformanceRowExample is a possible row, shared by the row type's example and the
// envelope's so the two cannot disagree.
var creativePerformanceRowExample = map[string]any{
	"creative_id": "1234567", "impressions": 9000, "clicks": 270, "ctr": 3.0,
	"spend": 412.5, "conversions": 4, "leads": 12, "lead_form_opens": 30,
	"engagement": linkedInEngagementExample,
}

// CreativePerformanceRow is one creative's delivery over the window.
var CreativePerformanceRow = Type("creative-performance-row", func() {
	Attribute("creative_id", String, "LinkedIn's numeric creative id, the tail of urn:li:sponsoredCreative:<id> — the id the account monitor's creative_review.creatives name.", func() {
		Pattern(`^[1-9][0-9]{0,18}$`)
		Example("1234567")
	})
	Attribute("impressions", Int64, "Impressions over the window", func() { Example(9000) })
	Attribute("clicks", Int64, "Clicks over the window (LinkedIn's chargeable clicks)", func() { Example(270) })
	Attribute("ctr", Float64, "Click-through rate in percent (clicks / impressions × 100), the account monitor rows' unit; 0 when impressions is 0", func() { Example(3.0) })
	Attribute("spend", Float64, "Spend over the window in the ad account's own currency (LinkedIn's costInLocalCurrency, named by `currency`), the account monitor's unit. ABSENT when LinkedIn's value is an explicit null or would not parse: not measured, never 0 (an omitted value reads as 0, as on the account monitor).", func() { Example(412.5) })
	Attribute("conversions", Int64, "LinkedIn's externalWebsiteConversions over the window. ABSENT when LinkedIn did not report it: not measured, never 0.", func() { Example(4) })
	Attribute("leads", Int64, "Lead gen form submissions (oneClickLeads). ABSENT when LinkedIn did not report it.", func() { Example(12) })
	Attribute("lead_form_opens", Int64, "Lead gen form opens (oneClickLeadFormOpens). ABSENT when LinkedIn did not report it.", func() { Example(30) })
	Attribute("engagement", LinkedInEngagement, "The creative's engagement counts, reach and frequency (#931). ABSENT when nothing was measured.")
	Required("creative_id", "impressions", "clicks", "ctr")
	Example(creativePerformanceRowExample)
})

// CampaignCreativePerformance is the read's envelope.
var CampaignCreativePerformance = Type("campaign-creative-performance", func() {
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
	Attribute("currency", String, "ISO 4217 currency of `spend`, the ad account's own, read from the ad account. ABSENT when it could not be read; a failed currency read never fails the creatives.", func() {
		Pattern(`^[A-Z]{3}$`)
		Example("USD")
	})
	Attribute("read_at", String, "When LinkedIn was read (RFC 3339, UTC)", func() {
		Format(FormatDateTime)
		Example("2026-12-19T10:00:00Z")
	})
	Attribute("creatives", ArrayOf(CreativePerformanceRow), "Every creative LinkedIn reported activity for in the window, by spend then impressions (both descending), then creative id. A creative that did not deliver in the window is ABSENT (LinkedIn omits it), so match rows to the campaign's creatives by creative_id and read a missing one as no delivery.")
	Required("campaign_id", "platform_campaign_id", "platform", "days", "window_start", "window_end", "read_at", "creatives")
	Example(map[string]any{
		"campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff", "platform_campaign_id": "312345678",
		"platform": "linkedin-ads", "days": 30, "window_start": "2026-11-20", "window_end": "2026-12-19",
		"currency": "USD", "read_at": "2026-12-19T10:00:00Z",
		"creatives": []map[string]any{creativePerformanceRowExample},
	})
})

// creativePerformanceMethod declares get-campaign-creative-performance inside the briefs Service.
func creativePerformanceMethod() {
	Method("get-campaign-creative-performance", func() {
		Description("Read a LinkedIn campaign's delivery PER CREATIVE (#917): impressions, clicks, CTR, spend, " +
			"conversions, leads, lead form opens and engagement (video, landing page, document and total engagement counts, reach and frequency; #931), over the same trailing `days` window as the account monitor " +
			"(UTC days, today included), or the UTC days start_date..end_date when both are given (#984; at most 6 months back, and reach is then read only for a range of up to 92 days), live from LinkedIn's Ad Analytics API with one pivot=CREATIVE request " +
			"filtered by this campaign and its ad account, projecting the account monitor's own metrics. A pure " +
			"read: nothing is persisted and nothing but the read is sent to LinkedIn, so the read itself has no feature flag; " +
			"engagement.reach and engagement.frequency come from one more best-effort call made only where the deployment " +
			"sets LINKEDIN_ADS_REACH_ENABLED to \"true\", and are absent otherwise; engagement.member_follows and " +
			"engagement.member_profile_clicks (#1008) likewise, behind LINKEDIN_ADS_MEMBER_METRICS_ENABLED. " +
			"LinkedIn only: a campaign on any other platform is **400**. **409** when the campaign is not " +
			"provisioned, does not record the ad account it was created under, belongs to another ad account than " +
			"the connection, or the connection has no ad account selected or is not usable. **404** when the " +
			"project has no connection for the channel. **500** when the LF system connection is missing or " +
			"unusable or credentials cannot be decrypted. **503** when LinkedIn could not be read or its answer " +
			"could not be trusted (a repeated key, an element naming no creative, more than one, or one twice, a null or negative count or clicks without impressions, a next page, or " +
			"15,000 elements).")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// No Default(): with one, Goa makes the field a non-pointer and its generated client
			// always sends days, so an unset Days goes out as days=0 and is refused. The service
			// applies the default instead (design/google_ads_lookups.go's limit).
			Attribute("days", Int, "Trailing days to read (7-90), the account monitor's `days`. Defaults to 30 when omitted. With start_date/end_date, leave it out; days, which stays 7-90, is accepted there only when it equals the range's length (400 otherwise).", func() {
				Minimum(monitorDaysMin)
				Maximum(monitorDaysMax)
				Example(30)
			})
			linkedInReadRangeAttrs()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(CampaignCreativePerformance)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/creative-performance")
			Header("bearer_token:Authorization")
			Param("days")
			Param("start_date")
			Param("end_date")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}

// linkedInReadRangeAttrs declares the optional custom range (#984) the per-campaign LinkedIn reads
// accept instead of `days`. The service enforces the pairing and the bounds (a range Goa cannot
// express), so a refusal there is the same 400 whichever read is asked.
func linkedInReadRangeAttrs() {
	Attribute("start_date", String, "First UTC calendar day to read, inclusive (YYYY-MM-DD). Optional: send with end_date and without days (or with days equal to the range's length, for a range of 7-90 days), "+
		"for a custom range instead of the trailing days. 400 when it is not before end_date (LinkedIn needs the end after the start, so a range covers at least 2 days), or on or before the same day 6 months ago (UTC): "+
		"LinkedIn rounds an older date to its month, so it would answer for other days.", func() {
		Format(FormatDate)
		Example("2026-11-01")
	})
	Attribute("end_date", String, "Last UTC calendar day to read, inclusive (YYYY-MM-DD). Optional: send with start_date. 400 when it is after today (UTC). For the trailing days, omit both date keys: a blank value is a 400.", func() {
		Format(FormatDate)
		Example("2026-11-30")
	})
}
