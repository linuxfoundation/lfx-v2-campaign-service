// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"strings"
	"testing"
)

// #829: a Display campaign's age-range and gender exclusions go on every Display ad group as
// negative adGroupCriteria, beside the income and parental-status exclusions, and never on
// the campaign. The campaign-level shape was never probed on Display; the ad-group one was.

// The single group: the campaign criteria mutate keeps the language and loses the
// demographics, and the group's one criteria mutate carries every exclusion.
func TestCreateDisplayCampaign_AgeGenderExclusionsOnAdGroup(t *testing.T) {
	rig, c, base := newDisplayRig(t, displayImages(t), nil)
	in := displayInput(base)
	in.Languages = []string{"en"}
	in.ExcludedAgeRanges = []string{"18-24", "65+"}
	in.ExcludedGenders = []string{"male"}
	in.ExcludedIncomeRanges = []string{"INCOME_RANGE_0_50"}
	res, err := c.CreateDisplayCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}

	campaignCriteria := rig.sent("campaignCriteria:mutate")
	if len(campaignCriteria) != 1 {
		t.Fatalf("got %d campaign criteria mutates, want 1 (the language)", len(campaignCriteria))
	}
	sameJSON(t, campaignCriteria[0], `{"operations":[{"create":{"campaign":"customers/1234567890/campaigns/222",`+
		`"language":{"languageConstant":"languageConstants/1000"}}}]}`)

	adGroupCriteria := rig.sent("adGroupCriteria:mutate")
	if len(adGroupCriteria) != 1 {
		t.Fatalf("got %d ad group criteria mutates, want 1", len(adGroupCriteria))
	}
	g := `"adGroup":"customers/1234567890/adGroups/333","negative":true`
	sameJSON(t, adGroupCriteria[0], `{"operations":[
		{"create":{`+g+`,"incomeRange":{"type":"INCOME_RANGE_0_50"}}},
		{"create":{`+g+`,"ageRange":{"type":"AGE_RANGE_18_24"}}},
		{"create":{`+g+`,"ageRange":{"type":"AGE_RANGE_65_UP"}}},
		{"create":{`+g+`,"gender":{"type":"MALE"}}}]}`)

	if got := strings.Join(res.TargetingCriterionIDs, ","); got != "700" {
		t.Errorf("TargetingCriterionIDs = %s, want the language alone", got)
	}
	if got := strings.Join(res.AdGroupDemographicCriteriaIDs, ","); got != "800,801,802,803" {
		t.Errorf("AdGroupDemographicCriteriaIDs = %s, want all four exclusions", got)
	}
	if !containsStep(res.Steps, "Campaign targeting applied: 1 criteria (1 language(s))") {
		t.Errorf("steps = %v, want the campaign step to count the language alone", res.Steps)
	}
	if !containsStep(res.Steps, "Ad group exclusions applied: 4 criteria (1 income range exclusion(s); 2 age range exclusion(s); 1 gender exclusion(s))") {
		t.Errorf("steps = %v, want the ad group step to count every exclusion", res.Steps)
	}
}

// Age and gender exclusions alone leave the campaign with no criteria mutate at all.
func TestCreateDisplayCampaign_AgeGenderOnlySendsNoCampaignCriteria(t *testing.T) {
	rig, c, base := newDisplayRig(t, displayImages(t), nil)
	in := displayInput(base)
	in.ExcludedGenders = []string{"FEMALE"}
	if _, err := c.CreateDisplayCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	if got := rig.sent("campaignCriteria:mutate"); len(got) != 0 {
		t.Errorf("campaign criteria mutates = %v, want none", got)
	}
	criteria := rig.sent("adGroupCriteria:mutate")
	if len(criteria) != 1 {
		t.Fatalf("got %d ad group criteria mutates, want 1", len(criteria))
	}
	sameJSON(t, criteria[0], `{"operations":[{"create":{"adGroup":"customers/1234567890/adGroups/333",`+
		`"negative":true,"gender":{"type":"FEMALE"}}}]}`)
}

// Every named group gets the exclusions; none reach a campaign criteria mutate.
func TestCreateDisplayCampaign_AgeGenderExclusionsOnEveryGroup(t *testing.T) {
	rig, c, base := newDisplayRig(t, twoDisplayGroupImages(t), nil)
	in := twoDisplayGroupInput(base)
	in.ExcludedAgeRanges = []string{"AGE_RANGE_UNDETERMINED"}
	res, err := c.CreateDisplayCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	for _, body := range rig.sent("campaignCriteria:mutate") {
		if strings.Contains(body, "ageRange") {
			t.Errorf("campaign criteria mutate carries an age range: %s", body)
		}
	}
	var groups []string
	for _, body := range rig.sent("adGroupCriteria:mutate") {
		if strings.Contains(body, `"ageRange":{"type":"AGE_RANGE_UNDETERMINED"}`) {
			if !strings.Contains(body, `"negative":true`) {
				t.Errorf("age exclusion sent without negative: %s", body)
			}
			groups = append(groups, rigAdGroupRe.FindStringSubmatch(body)[1])
		}
	}
	if got := strings.Join(groups, ","); got != "333,334" {
		t.Errorf("age exclusion sent on ad groups %q, want 333,334", got)
	}
	if len(res.AdGroups) != 2 || len(res.AdGroups[0].DemographicCriteriaIDs) != 1 || len(res.AdGroups[1].DemographicCriteriaIDs) != 1 {
		t.Errorf("AdGroups = %+v, want one demographic criterion id on each group", res.AdGroups)
	}
}

// Targeting beside an exclusion of the same dimension sends the excluded value ONCE: as the
// exclusion, never again as a complement negative.
func TestCreateDisplayCampaign_AgeExclusionBesideTargetingSentOnce(t *testing.T) {
	rig, c, base := newDisplayRig(t, displayImages(t), nil)
	in := displayInput(base)
	in.ExcludedAgeRanges = []string{"18-24"}
	in.DisplayDemographics = DisplayDemographics{AgeRanges: []string{"25-34"}}
	if _, err := c.CreateDisplayCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	criteria := rig.sent("adGroupCriteria:mutate")
	if len(criteria) != 1 {
		t.Fatalf("got %d ad group criteria mutates, want 1", len(criteria))
	}
	if n := strings.Count(criteria[0], "AGE_RANGE_18_24"); n != 1 {
		t.Errorf("AGE_RANGE_18_24 sent %d times, want once: %s", n, criteria[0])
	}
	if got := rig.sent("campaignCriteria:mutate"); len(got) != 0 {
		t.Errorf("campaign criteria mutates = %v, want none", got)
	}
}

// Search and Video keep their age and gender exclusions on the campaign: the move is
// Display's alone.
func TestPreflight_AgeGenderExclusionLevelByChannel(t *testing.T) {
	c := NewClient(testCreds(), testAccount())
	for _, tc := range []struct {
		kind       string
		in         CampaignInput
		onCampaign bool
	}{
		{campaignKindSearch, sampleInput(), true},
		{campaignKindVideo, videoInput(), true},
		{campaignKindDisplay, displayInput("https://cdn.example.org"), false},
	} {
		in := tc.in
		in.ExcludedAgeRanges = []string{"18-24"}
		in.ExcludedGenders = []string{"MALE"}
		pf, err := c.preflightCampaignKind(tc.kind, in)
		if err != nil {
			t.Fatalf("%s preflight: %v", tc.kind, err)
		}
		campaignLevel := len(pf.criteria.ageRanges) + len(pf.criteria.genders)
		adGroupLevel := len(pf.adGroupDemographics.ageRanges) + len(pf.adGroupDemographics.genders)
		if tc.onCampaign && (campaignLevel != 2 || adGroupLevel != 0) {
			t.Errorf("%s: campaign %d, ad group %d, want both exclusions on the campaign", tc.kind, campaignLevel, adGroupLevel)
		}
		if !tc.onCampaign && (campaignLevel != 0 || adGroupLevel != 2) {
			t.Errorf("%s: campaign %d, ad group %d, want both exclusions on the ad group", tc.kind, campaignLevel, adGroupLevel)
		}
	}
}
