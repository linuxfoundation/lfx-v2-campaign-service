// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// LinkedInEngagement is a LinkedIn campaign's or creative's engagement over a monitor window
// (#931): LinkedIn row L15. Every field is nil when LinkedIn did not report it (or reported a
// negative count): not measured, never zero. Which fields mean anything depends on the ad's
// format — video counts on a video ad, document counts on a document ad — and LinkedIn may report
// 0 for the others, so a renderer picks the columns by format.
type LinkedInEngagement struct {
	// VideoViews and VideoCompletions are Ad Analytics' videoViews and videoCompletions.
	VideoViews       *int64
	VideoCompletions *int64
	// LandingPageClicks is landingPageClicks: clicks that took the member to the ad's landing page.
	LandingPageClicks *int64
	// TotalEngagements is totalEngagements: every member interaction with the ad.
	TotalEngagements *int64
	// DocumentFirstQuartileCompletions and DocumentCompletions are a document ad's reads to 25%
	// and to the end. LinkedIn's API has no "document opened" metric.
	DocumentFirstQuartileCompletions *int64
	DocumentCompletions              *int64
	// Reach is approximateMemberReach: LinkedIn's estimate of the unique members with at least one
	// impression, read in its own call. nil when that call was not made (a window over LinkedIn's
	// 92-day reach limit), failed, or could not be trusted.
	Reach *int64
	// Frequency is impressions / Reach over the same window: the average impressions per member
	// reached. nil whenever Reach is nil or 0.
	Frequency *float64
	// MemberFollows and MemberProfileClicks are memberFollows and memberProfileClicks (#1008):
	// follows of the sponsored member's profile, and clicks on the profile of the member whose post
	// the ad sponsors (member profiles, not a company page). LinkedIn reports them only for
	// Sponsored Updates such as Thought Leader Ads, and they are read in their own call; nil when
	// that call was not made, failed or could not be trusted, or LinkedIn reported no count.
	MemberFollows       *int64
	MemberProfileClicks *int64
}

// IsZero reports whether nothing was measured, so a reader can omit the block.
func (e *LinkedInEngagement) IsZero() bool {
	return e == nil || (e.VideoViews == nil && e.VideoCompletions == nil && e.LandingPageClicks == nil &&
		e.TotalEngagements == nil && e.DocumentFirstQuartileCompletions == nil && e.DocumentCompletions == nil &&
		e.Reach == nil && e.Frequency == nil && e.MemberFollows == nil && e.MemberProfileClicks == nil)
}

// SetReach records reach and derives Frequency from impressions. A negative reach is not a
// measurement and leaves both nil; a zero reach is kept, with no frequency.
func (e *LinkedInEngagement) SetReach(reach int64, impressions int64) {
	if reach < 0 {
		e.Reach, e.Frequency = nil, nil
		return
	}
	r := reach
	e.Reach = &r
	e.Frequency = nil
	if reach > 0 && impressions >= 0 {
		f := float64(impressions) / float64(reach)
		e.Frequency = &f
	}
}
