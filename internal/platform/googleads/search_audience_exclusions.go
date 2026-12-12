// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

// Search campaign-level user-list exclusions (#762).
//
// A Search campaign excludes CampaignInput.ExcludedAudienceSegments as CAMPAIGN-level negative
// user-list criteria, the same campaignCriteria:mutate the Display cascade sends (#475,
// createCampaignAudienceExclusions), so they cover every ad group. The paid-media reviewer uses it
// to keep a Search campaign off the event's current registrants, a user list built in Google Ads
// from Segment or HubSpot, so spend goes to people who have not registered yet.

import "strings"

// validateSearchExcludedUserLists returns the validated user lists a Search campaign excludes, nil
// on any other kind or when none were named. Each must be a user list on THIS account, as on
// Display (validateDisplayExcludedUserLists). A list the campaign also observes, at the campaign
// level (CampaignAudienceSegments) or on an ad group (AudienceSegments, or an AdGroups entry's), is
// refused: a list is named once.
func validateSearchExcludedUserLists(kind, customerID string, in CampaignInput) ([]string, error) {
	if kind != campaignKindSearch || len(in.ExcludedAudienceSegments) == 0 {
		return nil, nil
	}
	excluded, err := validateDisplayExcludedUserLists("ExcludedAudienceSegments", customerID, in.ExcludedAudienceSegments)
	if err != nil {
		return nil, err
	}
	observed := []struct {
		owner string
		lists []string
	}{
		{"the campaign observes", in.CampaignAudienceSegments},
		{"the ad group observes", in.AudienceSegments},
	}
	for _, g := range in.AdGroups {
		observed = append(observed, struct {
			owner string
			lists []string
		}{"an ad group observes", g.AudienceSegments})
	}
	for _, o := range observed {
		if err := refuseExcludedOverlap(o.owner, trimmedNames(o.lists), "the campaign excludes", excluded); err != nil {
			return nil, err
		}
	}
	return excluded, nil
}

// trimmedNames is names with surrounding space removed, the spelling every validator keeps.
func trimmedNames(names []string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, strings.TrimSpace(n))
	}
	return out
}
