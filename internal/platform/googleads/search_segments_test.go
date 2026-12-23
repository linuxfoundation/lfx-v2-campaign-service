// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"slices"
	"strings"
	"testing"
)

// C26 (#1091): a Search ad group's audience segments may also name user interests and custom
// audiences when GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED is on.

func TestValidateSearchAudienceSegments_FlagOn(t *testing.T) {
	in := []string{"customers/1/userLists/2", " customers/1/userInterests/3 ", "customers/1/customAudiences/4", "customers/1/userInterests/3"}
	got, err := validateSearchAudienceSegments(in, true)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	want := []string{"customers/1/userLists/2", "customers/1/userInterests/3", "customers/1/customAudiences/4"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestValidateSearchAudienceSegments_Refusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		seg  string
		on   bool
		want string
	}{
		{"user interest, flag off", "customers/1/userInterests/3", false, "GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED"},
		{"custom audience, flag off", "customers/1/customAudiences/4", false, "GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED is off"},
		{"user interest, non-canonical id", "customers/1/userInterests/03", true, "does not spell its ids canonically"},
		{"another collection", "customers/1/customInterests/3", true, "is not a recognized resource name"},
		{"user interest with a trailing part", "customers/1/userInterests/3/x", true, "is not a recognized resource name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateSearchAudienceSegments([]string{tc.seg}, tc.on)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// Each segment sets exactly the arm its collection names.
func TestSearchAudienceArm(t *testing.T) {
	for seg, check := range map[string]func(adGroupCriterionCreate) bool{
		"customers/1/userLists/2": func(o adGroupCriterionCreate) bool {
			return o.UserList != nil && o.UserInterest == nil && o.CustomAudience == nil
		},
		"customers/1/userInterests/3": func(o adGroupCriterionCreate) bool {
			return o.UserInterest != nil && o.UserList == nil && o.CustomAudience == nil
		},
		"customers/1/customAudiences/4": func(o adGroupCriterionCreate) bool {
			return o.CustomAudience != nil && o.UserList == nil && o.UserInterest == nil
		},
	} {
		var op adGroupCriterionCreate
		searchAudienceArm(&op, seg)
		if !check(op) {
			t.Errorf("%s: arms = %+v", seg, op)
		}
	}
}

// The AdGroups list takes the same kinds under the same flag.
func TestPreflight_SearchSegmentsOnAnAdGroupsEntry(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	in := sampleInput()
	in.AdGroups = []AdGroupSpec{{Name: "Training", AudienceSegments: []string{"customers/1234567890/userInterests/80432"}}}
	if _, err := c.preflightCampaignKind(CampaignKindSearch, in); err == nil || !strings.Contains(err.Error(), "GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED") {
		t.Fatalf("flag off: err = %v, want the flag named", err)
	}
	in.SearchSegments = true
	if _, err := c.preflightCampaignKind(CampaignKindSearch, in); err != nil {
		t.Fatalf("flag on: err = %v", err)
	}
}

// A C26 segment on another account is refused before the budget, on the single group and on an
// AdGroups entry; a user list keeps the pre-C26 rule.
func TestPreflight_SearchSegmentsOnAnotherAccount(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	for _, seg := range []string{"customers/999/customAudiences/22", "customers/999/userInterests/80432"} {
		in := sampleInput()
		in.SearchSegments = true
		in.AudienceSegments = []string{seg}
		if _, err := c.preflightCampaignKind(CampaignKindSearch, in); err == nil || !strings.Contains(err.Error(), `is on customer "999"`) {
			t.Errorf("%s: err = %v, want the foreign-account refusal", seg, err)
		}
		in.AudienceSegments = nil
		in.AdGroups = []AdGroupSpec{{Name: "Training", AudienceSegments: []string{seg}}}
		if _, err := c.preflightCampaignKind(CampaignKindSearch, in); err == nil || !strings.Contains(err.Error(), `Training" audience segment`) {
			t.Errorf("%s on an AdGroups entry: err = %v, want the group named", seg, err)
		}
	}
	in := sampleInput()
	in.SearchSegments = true
	in.AudienceSegments = []string{"customers/999/userLists/11"}
	if _, err := c.preflightCampaignKind(CampaignKindSearch, in); err != nil {
		t.Errorf("a user list keeps the pre-C26 rule: err = %v", err)
	}
}
