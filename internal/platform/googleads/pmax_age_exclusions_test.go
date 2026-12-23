// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// C10 (#1010): Performance Max age exclusions behind GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED
// (CampaignInput.PMaxAgeExclusions).

// With the flag on, the age ranges ride in the Step 4 campaignCriteria:mutate as negative
// ageRange creates, before the asset group.
func TestCreatePerformanceMaxCampaign_AttachesAgeExclusions(t *testing.T) {
	criteriaH, readCriteria := capturedMutate(2, campaignCriterionName)
	h, order := pmaxNegativesCascade(t, criteriaH)
	srv := demandGenTLSServer(t, h)
	c := demandGenClient(t, srv)

	in := demandGenInput()
	in.PerformanceMaxCreative = pmaxCreativeAt(srv.URL)
	in.PMaxAgeExclusions = true
	in.ExcludedAgeRanges = []string{"18-24", "AGE_RANGE_65_UP"}

	res, err := c.CreatePerformanceMaxCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreatePerformanceMaxCampaign: %v", err)
	}
	body := string(readCriteria())
	for _, want := range []string{`"ageRange":{"type":"AGE_RANGE_18_24"}`, `"ageRange":{"type":"AGE_RANGE_65_UP"}`, `"negative":true`} {
		if !strings.Contains(body, want) {
			t.Errorf("campaignCriteria body = %s, want %s", body, want)
		}
	}
	seq := strings.Join(order(), " ")
	if ci, gi := strings.Index(seq, "campaignCriteria:mutate"), strings.Index(seq, "googleAds:mutate"); ci < 0 || gi < 0 || ci > gi {
		t.Errorf("mutate order = %q, want the age exclusions before the asset group", seq)
	}
	if res.AssetGroupID == "" {
		t.Error("no asset group recorded")
	}
}

func TestPreflight_PMaxAgeExclusionRefusals(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	base := func() CampaignInput {
		in := demandGenInput()
		in.PerformanceMaxCreative = pmaxCreativeAt("https://img.example.org")
		return in
	}
	every := []string{"18-24", "25-34", "35-44", "45-54", "55-64", "65+", "UNDETERMINED"}
	cases := map[string]struct {
		mutate func(*CampaignInput)
		want   string
	}{
		"flag off": {func(in *CampaignInput) { in.ExcludedAgeRanges = []string{"18-24"} },
			"GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED is off"},
		"every age range": {func(in *CampaignInput) { in.PMaxAgeExclusions, in.ExcludedAgeRanges = true, every },
			"excludes every age range"},
		"gender with the flag on": {func(in *CampaignInput) { in.PMaxAgeExclusions, in.ExcludedGenders = true, []string{"MALE"} },
			"gender exclusions are not supported on"},
		"unknown age range": {func(in *CampaignInput) { in.PMaxAgeExclusions, in.ExcludedAgeRanges = true, []string{"13-17"} },
			"must be one of"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			in := base()
			tc.mutate(&in)
			_, err := c.preflightCampaignKind(campaignKindPerformanceMax, in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
	// Six of seven (only UNDETERMINED left) is accepted: the campaign can still serve.
	in := base()
	in.PMaxAgeExclusions, in.ExcludedAgeRanges = true, every[:6]
	pf, err := c.preflightCampaignKind(campaignKindPerformanceMax, in)
	if err != nil {
		t.Fatalf("six age ranges: %v", err)
	}
	if len(pf.criteria.ageRanges) != 6 {
		t.Errorf("planned age ranges = %d, want 6", len(pf.criteria.ageRanges))
	}
	// Duplicates collapse, so naming one range twice among all seven is still every range.
	in = base()
	in.PMaxAgeExclusions, in.ExcludedAgeRanges = true, append([]string{"AGE_RANGE_18_24"}, every...)
	if _, err := c.preflightCampaignKind(campaignKindPerformanceMax, in); err == nil || !strings.Contains(err.Error(), "excludes every age range") {
		t.Errorf("err = %v, want every-age refusal after dedupe", err)
	}
}

// PMaxAgeExclusions is ignored off Performance Max, and the all-ages refusal is PMax-only: a
// Search or Video create excluding all seven age ranges is still accepted.
func TestPreflight_AgeExclusionRulesStayOnPMax(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	every := []string{"18-24", "25-34", "35-44", "45-54", "55-64", "65+", "UNDETERMINED"}
	for _, flag := range []bool{false, true} {
		in := demandGenInput()
		in.PMaxAgeExclusions, in.ExcludedAgeRanges = flag, every
		pf, err := c.preflightCampaignKind(campaignKindSearch, in)
		if err != nil {
			t.Fatalf("Search, flag %v: %v", flag, err)
		}
		if len(pf.criteria.ageRanges) != 7 {
			t.Errorf("Search, flag %v: planned age ranges = %d, want 7", flag, len(pf.criteria.ageRanges))
		}
	}
}

// A failed Step 4 on an age-only PMax plan names the demographic kind it did not apply.
func TestCriteriaFailureKinds_PMaxAgeOnly(t *testing.T) {
	kinds, effect := criteriaFailureKinds(criteriaPlan{ageRanges: []ageRangeInfo{{Type: "AGE_RANGE_18_24"}}})
	if !strings.Contains(kinds, "demographic") || !strings.Contains(effect, "demographics") {
		t.Errorf("failure kinds = %q / %q, want the demographic exclusion named", kinds, effect)
	}
}

// The age creates share Step 4's one atomic campaignCriteria:mutate with the language create
// and the device-row updates (#500): the exact body, and every result recorded in request order.
func TestCreatePerformanceMaxCampaign_AgeExclusionsShareTheDeviceBatch(t *testing.T) {
	criteriaH, readCriteria := pmaxDeviceCriteriaServer(func(name string) string { return name })
	srv := demandGenTLSServer(t, criteriaCascade(t, pmaxImages(t), criteriaH))
	c := demandGenClient(t, srv)

	in := pmaxDeviceInput(srv.URL)
	in.PMaxAgeExclusions = true
	in.ExcludedAgeRanges = []string{"18-24", "UNDETERMINED"}
	res, err := c.CreatePerformanceMaxCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreatePerformanceMaxCampaign: %v", err)
	}
	bodies := readCriteria()
	if len(bodies) != 1 {
		t.Fatalf("got %d campaignCriteria:mutate calls, want the one Step 4 batch", len(bodies))
	}
	var got, want any
	if err := json.Unmarshal([]byte(bodies[0]), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"operations":[
		{"create":{"campaign":"customers/1234567890/campaigns/222","language":{"languageConstant":"languageConstants/1000"}}},
		{"update":{"resourceName":"customers/1234567890/campaignCriteria/222~30004","bidModifier":0},"updateMask":"bid_modifier"},
		{"update":{"resourceName":"customers/1234567890/campaignCriteria/222~30002","bidModifier":0},"updateMask":"bid_modifier"},
		{"create":{"campaign":"customers/1234567890/campaigns/222","negative":true,"ageRange":{"type":"AGE_RANGE_18_24"}}},
		{"create":{"campaign":"customers/1234567890/campaigns/222","negative":true,"ageRange":{"type":"AGE_RANGE_UNDETERMINED"}}}
	]}`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("campaignCriteria:mutate body =\n%s\nwant the language, the two device updates and the two negative age ranges", bodies[0])
	}
	if n := len(res.TargetingCriterionIDs); n != 5 {
		t.Errorf("TargetingCriterionIDs = %v, want 5 (one per operation)", res.TargetingCriterionIDs)
	}
}
