// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Per-day read (get-campaign-daily-performance, #984): LinkedIn row LC16, the daily trend;
// Meta campaigns since #1009. Kept in
// its own file and declared by dailyPerformanceMethod() (called from the briefs Service in
// brief.go), as the per-creative read (#917) is.

// dailyPerformanceRowExample is a possible row, shared by the row type's example and the
// envelope's so the two cannot disagree.
var dailyPerformanceRowExample = map[string]any{
	"date": "2026-11-20", "impressions": 1840, "clicks": 41, "ctr": 2.2282608695652173, "spend": 96.4,
	"conversions": 3, "leads": 2, "lead_form_opens": 7,
}

// DailyPerformanceRow is one day's delivery.
var DailyPerformanceRow = Type("daily-performance-row", func() {
	Attribute("date", String, "The day these counters cover: a UTC day on LinkedIn, a day in the ad account's time zone on Meta", func() {
		Format(FormatDate)
		Example("2026-11-20")
	})
	Attribute("impressions", Int64, "Impressions that day", func() { Example(1840) })
	Attribute("clicks", Int64, "Clicks that day", func() { Example(41) })
	Attribute("ctr", Float64, "clicks / impressions, in percent; 0 when there were no impressions", func() { Example(2.2282608695652173) })
	Attribute("spend", Float64, "Spend in the ad account's own currency (named by `currency`): LinkedIn's costInLocalCurrency, Meta's spend. ABSENT when LinkedIn's value was null or would not parse: not measured, never 0. A Meta value like that fails the read (503).", func() { Example(96.4) })
	Attribute("conversions", Int64, "LinkedIn: externalWebsiteConversions, ABSENT when LinkedIn did not report it. Meta: the count of the campaign's recorded conversion event or custom conversion, as on get-campaign-metrics; ABSENT when neither is recorded, conversions reporting is off, Meta listed no such action that day, or Meta's count that day is not a whole number.", func() { Example(3) })
	Attribute("leads", Int64, "LinkedIn's oneClickLeads, lead form submissions. ABSENT when LinkedIn did not report it, and always on Meta.", func() { Example(2) })
	Attribute("lead_form_opens", Int64, "LinkedIn's oneClickLeadFormOpens. ABSENT when LinkedIn did not report it, and always on Meta.", func() { Example(7) })
	Required("date", "impressions", "clicks", "ctr")
	Example(dailyPerformanceRowExample)
})

// CampaignDailyPerformance is the read's envelope.
var CampaignDailyPerformance = Type("campaign-daily-performance", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "The platform's campaign id that was read", func() { Example("312345678") })
	Attribute("platform", String, "The campaign's platform", func() {
		Enum("linkedin-ads", "meta-ads")
		Example("linkedin-ads")
	})
	Attribute("days", Int, "The number of days in the window: the trailing days requested, or the days in start_date..end_date", func() { Example(30) })
	Attribute("window_start", String, "First day of the window, inclusive (the requested start_date when one was given)", func() {
		Format(FormatDate)
		Example("2026-11-20")
	})
	Attribute("window_end", String, "Last day of the window, inclusive: today (UTC), or the requested end_date", func() {
		Format(FormatDate)
		Example("2026-12-19")
	})
	Attribute("currency", String, "ISO 4217 currency of `spend`, the ad account's own. ABSENT when it could not be read; a failed currency read never fails the days. On Meta it comes with the days, so it is ABSENT when no day had delivery.", func() {
		Pattern(`^[A-Z]{3}$`)
		Example("USD")
	})
	Attribute("read_at", String, "When the platform was read (RFC 3339, UTC)", func() {
		Format(FormatDateTime)
		Example("2026-12-19T10:00:00Z")
	})
	Attribute("daily", ArrayOf(DailyPerformanceRow), "Every day the platform reported activity for the campaign in the window, oldest first. A day with no delivery is ABSENT (the platform omits it), so read a missing day as no delivery.")
	Required("campaign_id", "platform_campaign_id", "platform", "days", "window_start", "window_end", "read_at", "daily")
	Example(map[string]any{
		"campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff", "platform_campaign_id": "312345678",
		"platform": "linkedin-ads", "days": 30, "window_start": "2026-11-20", "window_end": "2026-12-19",
		"currency": "USD", "read_at": "2026-12-19T10:00:00Z",
		"daily": []map[string]any{dailyPerformanceRowExample},
	})
})

// dailyPerformanceMethod declares get-campaign-daily-performance inside the briefs Service.
func dailyPerformanceMethod() {
	Method("get-campaign-daily-performance", func() {
		Description("Read a LinkedIn or Meta campaign's delivery PER DAY (#984, #1009), the daily trend: impressions, clicks, CTR, " +
			"spend, conversions, leads and lead form opens for each day, over the trailing `days` (today, UTC, included) " +
			"or the days start_date..end_date. **LinkedIn**: live from the Ad Analytics API with one pivot=CAMPAIGN, " +
			"timeGranularity=DAILY request filtered by this campaign and its ad account. LinkedIn keeps daily data for 6 " +
			"months, so a start on or before the same day 6 months ago is refused (400), as are the other range refusals of " +
			"the creative and conversion reads. **Meta** (#1009): live from the Insights API with time_range and " +
			"time_increment=1 on the campaign; the days are the ad account's own (its time zone), a range may be a single " +
			"day, and a start on or before the same day 37 months ago is refused (400). A pure read: nothing is persisted " +
			"and nothing but the read is sent to the platform, so it has no feature flag. A campaign on any other platform " +
			"is **400**. **409** when " +
			"the campaign is not provisioned, does not record the ad account it was created under, belongs to another ad " +
			"account than the connection, when its stored platform campaign id is not a valid Meta campaign id or Meta " +
			"reports the campaign under another ad account (re-dispatch it), or the connection has no ad account selected or is not usable. **404** when the " +
			"project has no connection for the channel. **500** when the LF system connection is missing or unusable or " +
			"credentials cannot be decrypted. **503** when the platform could not be read or its answer could not be trusted " +
			"(a repeated key, an element naming another campaign or none, a day outside the window, not a single day, or " +
			"twice, a null or negative count; on LinkedIn also clicks without impressions, a next page, or 15,000 elements: LinkedIn caps " +
			"a response there with no paging, so a cut-off answer is refused rather than returned in part).")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// No Default(), for get-campaign-creative-performance's reason: the service applies it.
			Attribute("days", Int, "Trailing days to read (7-90). Defaults to 30 when omitted. With start_date/end_date, leave it out; days, which stays 7-90, is accepted there only when it equals the range's length (400 otherwise).", func() {
				Minimum(monitorDaysMin)
				Maximum(monitorDaysMax)
				Example(30)
			})
			dailyPerformanceRangeAttrs()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(CampaignDailyPerformance)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/daily-performance")
			Header("bearer_token:Authorization")
			Param("days")
			Param("start_date")
			Param("end_date")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}

// dailyPerformanceRangeAttrs declares the daily read's optional custom range. Not
// linkedInReadRangeAttrs: how far back a range may start, and whether one day is a range, depend on
// the campaign's platform. The service enforces both.
func dailyPerformanceRangeAttrs() {
	Attribute("start_date", String, "First calendar day to read, inclusive (YYYY-MM-DD). Optional: send with end_date and without days (or with days equal to the range's length, for a range of 7-90 days), "+
		"for a custom range instead of the trailing days. LinkedIn: 400 when it is not before end_date (a range covers at least 2 days), or on or before the same day 6 months ago (UTC). "+
		"Meta: 400 when it is after end_date, or on or before the same day 37 months ago (UTC).", func() {
		Format(FormatDate)
		Example("2026-11-01")
	})
	Attribute("end_date", String, "Last calendar day to read, inclusive (YYYY-MM-DD). Optional: send with start_date. 400 when it is after today (UTC). For the trailing days, omit both date keys: a blank value is a 400.", func() {
		Format(FormatDate)
		Example("2026-11-30")
	})
}
