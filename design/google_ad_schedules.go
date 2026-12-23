// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Google Ads ad schedule read and change (get-/update-google-ad-schedules, C18 / G30, #1079). Kept
// in its own file and declared by googleAdSchedulesMethods() (called from the briefs Service in
// brief.go), as the location change is.

// GoogleAdScheduleInterval is one ad schedule interval: serve on day_of_week from
// start_hour:start_minute up to end_hour:end_minute, in the ad account's time zone.
var GoogleAdScheduleInterval = Type("google-ad-schedule-interval", func() {
	Description("One ad schedule interval. Days and times are in the Google Ads account's time zone, as Google applies them; they are sent unchanged, not converted from the caller's time zone.")
	Attribute("day_of_week", String, "MONDAY..SUNDAY (case-insensitive on input).", func() {
		MaxLength(9)
		Example("MONDAY")
	})
	Attribute("start_hour", Int, "0..23", func() {
		Minimum(0)
		Maximum(23)
		Example(9)
	})
	Attribute("start_minute", Int, "0, 15, 30 or 45", func() {
		Enum(0, 15, 30, 45)
		Example(0)
	})
	Attribute("end_hour", Int, "1..24; 24 is midnight at the end of the day, with end_minute 0.", func() {
		Minimum(1)
		Maximum(24)
		Example(17)
	})
	Attribute("end_minute", Int, "0, 15, 30 or 45", func() {
		Enum(0, 15, 30, 45)
		Example(0)
	})
	Attribute("bid_modifier", Float64, "Optional bid adjustment for the interval, 0.1..10.0. Absent means none. Not accepted on Demand Gen.", func() {
		Minimum(0.1)
		Maximum(10.0)
		Example(1.2)
	})
	Required("day_of_week", "start_hour", "start_minute", "end_hour", "end_minute")
})

// GoogleAdSchedules is a Google Ads campaign's ad schedule as Google reports it.
var GoogleAdSchedules = Type("google-ad-schedules", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id", func() { Example("21345678901") })
	Attribute("channel_type", String, "Google's advertising_channel_type (SEARCH, DISPLAY, DEMAND_GEN, PERFORMANCE_MAX, ...).", func() { Example("SEARCH") })
	Attribute("ad_schedules", ArrayOf(GoogleAdScheduleInterval), "The intervals, sorted by day (MONDAY first) then start. Empty means the campaign serves around the clock. After a change it is the campaign read again.")
	Attribute("editable", Boolean, "Whether update-google-ad-schedules accepts this campaign: false when it was not created by this service, is removed, is a channel this service does not create, or holds an interval that is not ENABLED, or is Demand Gen with an interval adjusted in Google Ads.", func() { Example(true) })
	Attribute("bid_modifier_allowed", Boolean, "Whether intervals may carry a bid_modifier: false on Demand Gen.", func() { Example(true) })
	Attribute("added", Int, "On a change, how many intervals were created. 0 on a read and when nothing changed.", func() { Example(1) })
	Attribute("removed", Int, "On a change, how many intervals were removed. 0 on a read and when nothing changed.", func() { Example(1) })
	Attribute("updated", Int, "On a change, how many kept intervals had their bid modifier changed. 0 on a read and when nothing changed.", func() { Example(0) })
	Required("campaign_id", "platform_campaign_id", "channel_type", "ad_schedules", "editable", "bid_modifier_allowed", "added", "removed", "updated")
})

// googleAdSchedulesErrorsDoc is the error contract the read and the change share.
const googleAdSchedulesErrorsDoc = "Google Ads only: a campaign on any other platform is **400**. **409** when the campaign is not " +
	"provisioned, its recorded Google id cannot address a request, it does not record the customer it was created under " +
	"(re-dispatch), it belongs to a different customer than the project's connection, or the connection has no ad account " +
	"selected or is not usable. **404** with no connection, or when Google holds no campaign with this id. **500** when " +
	"the LF system connection is missing or unusable or credentials cannot be decrypted. **503** when Google could not be " +
	"read or its answer could not be trusted."

// googleAdSchedulesMethods declares the read and the change inside the briefs Service.
func googleAdSchedulesMethods() {
	Method("get-google-ad-schedules", func() {
		Description("Read a Google Ads campaign's AD SCHEDULE (C18 / G30, #1079): its intervals and whether " +
			"update-google-ad-schedules accepts it. Two GAQL reads; nothing is persisted and nothing is written, so there " +
			"is no feature flag. " + googleAdSchedulesErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(GoogleAdSchedules)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-ad-schedules")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("update-google-ad-schedules", func() {
		Description("Set a live Google Ads campaign's AD SCHEDULE (C18 / G30, #1079). Days and times are in the ad account's time " +
			"zone and are sent unchanged. ad_schedules is the full new list; " +
			"[] over raw HTTP, or clear_ad_schedules true, removes every interval so the campaign serves around the clock. " +
			"Intervals follow the create path (googleAdsConfig.adSchedules): no overlaps on a day, at most 6 per day and 42 " +
			"in all, an end after the start, and a bid_modifier of 0.1..10.0 (none on Demand Gen). The list is the full new schedule: " +
			"a kept interval sent without bid_modifier has its adjustment cleared. The current criteria are " +
			"read, and what to remove, which kept intervals change only their bid modifier, and what to create are sent in " +
			"ONE atomic campaignCriteria:mutate (removes first). Search, Display, Performance Max and Demand Gen. Every other " +
			"criterion is left as it is. A campaign already serving exactly as asked is answered with no write; otherwise " +
			"the schedule is read again after the write and that read is returned. Nothing is persisted on the campaign row. " +
			"**400** for a request fault: an interval that breaks the rules, a bid modifier on Demand Gen, Google's definite " +
			"refusal, or while GOOGLE_ADS_AD_SCHEDULE_UPDATE_ENABLED is not \"true\" (before Google is contacted). **409** " +
			"also when the campaign was not created by this service, is REMOVED in Google Ads, is a channel this service " +
			"does not create, holds an interval that is not ENABLED, is Demand Gen with an interval adjusted in Google Ads, or " +
			"Google did not report its status or channel; nothing " +
			"was changed. Also **409** while another write to the campaign is in progress (retry). **503** when the change " +
			"is unconfirmed, including when the read after the write does not show it: read the ad schedule again before " +
			"retrying. " + googleAdSchedulesErrorsDoc)
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Attribute("ad_schedules", ArrayOf(GoogleAdScheduleInterval), "The full list of intervals.", func() {
				MaxLength(42)
			})
			Attribute("clear_ad_schedules", Boolean, "True to remove every interval so the campaign serves around the clock. Use it rather than an empty ad_schedules from a generated client, which drops an empty list. Refused (400) together with a non-empty ad_schedules.", func() {
				Default(false)
				Example(false)
			})
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(GoogleAdSchedules)
		commonBriefErrors()
		HTTP(func() {
			PUT("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/google-ad-schedules")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}
