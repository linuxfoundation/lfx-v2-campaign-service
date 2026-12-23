// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// LinkedIn engagement metrics (#931): LinkedIn row L15. One type, carried by the account monitor's
// campaign rows and the per-creative read's rows, so the two describe the same counts the same way.

// linkedInEngagementExample is a possible block for a video ad.
var linkedInEngagementExample = map[string]any{
	"video_views": 5200, "video_completions": 1800, "landing_page_clicks": 240,
	"total_engagements": 610, "reach": 4100, "frequency": 2.2, "member_follows": 14, "member_profile_clicks": 37,
}

// LinkedInEngagement is a LinkedIn campaign's or creative's engagement over the window.
var LinkedInEngagement = Type("linkedin-engagement", func() {
	Description("LinkedIn Ads only (#931): engagement over the window, from the same Ad Analytics read as the row's other metrics, " +
		"except reach and the member counts, each read in its own call where the deployment enables it. Every field is ABSENT when LinkedIn did not report it (or reported a negative " +
		"count): not measured, never 0. Which fields mean anything depends on the ad's format — the video counts on a video ad, " +
		"the document counts on a document ad — and LinkedIn may report 0 for the others, so pick the columns by format.")
	Attribute("video_views", Int64, "Ad Analytics videoViews.", func() { Minimum(0); Example(5200) })
	Attribute("video_completions", Int64, "Ad Analytics videoCompletions: views watched to the end.", func() { Minimum(0); Example(1800) })
	Attribute("landing_page_clicks", Int64, "Ad Analytics landingPageClicks: clicks that took the member to the ad's landing page.", func() { Minimum(0); Example(240) })
	Attribute("total_engagements", Int64, "Ad Analytics totalEngagements: every member interaction with the ad.", func() { Minimum(0); Example(610) })
	Attribute("document_first_quartile_completions", Int64, "Ad Analytics documentFirstQuartileCompletions: document ad reads to 25%. LinkedIn's API has no \"document opened\" metric; this is the nearest.", func() { Minimum(0); Example(90) })
	Attribute("document_completions", Int64, "Ad Analytics documentCompletions: document ad reads to the end.", func() { Minimum(0); Example(30) })
	Attribute("reach", Int64, "Ad Analytics approximateMemberReach: LinkedIn's estimate of the unique members with at least one impression, read in a separate best-effort call made only where the deployment enables it (LINKEDIN_ADS_REACH_ENABLED). ABSENT when that call was not made (the flag is off, or the window is over LinkedIn's 92-day reach limit), failed, or could not be trusted; a failed reach read never fails the row. Unique members do not add up across rows.", func() { Minimum(0); Example(4100) })
	Attribute("member_follows", Int64, "Ad Analytics memberFollows (#1008): follows of the sponsored MEMBER's profile (not a company page) from the ad. LinkedIn reports it only for Sponsored Updates such as Thought Leader Ads, and member follower ads. Read in a separate best-effort call made only where the deployment enables it (LINKEDIN_ADS_MEMBER_METRICS_ENABLED); ABSENT when that call was not made, failed or could not be trusted, or LinkedIn reported no count. Never 0 for missing.", func() { Minimum(0); Example(14) })
	Attribute("member_profile_clicks", Int64, "Ad Analytics memberProfileClicks (#1008): clicks on the profile of the member whose post the ad sponsors (not a company page). LinkedIn reports it only for Sponsored Updates such as Thought Leader Ads. Otherwise on member_follows' terms.", func() { Minimum(0); Example(37) })
	Attribute("frequency", Float64, "Average impressions per member reached: the row's impressions / reach over the same window. ABSENT whenever reach is absent or 0.", func() { Minimum(0); Example(2.2) })
	Example(linkedInEngagementExample)
})
