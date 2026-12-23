// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

// C28 (#974): user interests, life events and detailed demographics in the Demand Gen
// demographic Audience, behind GOOGLE_ADS_DG_AUDIENCE_SEGMENTS_ENABLED (passed in as
// CampaignInput.DemandGenAudienceSegments).

const (
	c28Interest = "customers/1234567890/userInterests/80432"
	c28Life     = "customers/1234567890/lifeEvents/22"
	c28Detailed = "customers/1234567890/detailedDemographics/31"
)

func c28Input() CampaignInput {
	in := demandGenInput()
	in.DemandGenAudienceSegments = true
	in.DemandGenDemographics = &DemandGenDemographics{
		AgeRanges:            []string{"25-34"},
		AudienceSegments:     []string{"customers/1234567890/userLists/1"},
		UserInterests:        []string{" " + c28Interest + " ", c28Interest, "customers/1234567890/userInterests/7"},
		LifeEvents:           []string{c28Life},
		DetailedDemographics: []string{c28Detailed},
	}
	return in
}

// With the flag on, each kind lands in the audienceSegments dimension after the user lists,
// deduplicated and sorted, and the summary counts them.
func TestValidateDemandGenDemographics_GoogleSegments(t *testing.T) {
	p, err := validateDemandGenDemographics(campaignKindDemandGen, "1234567890", "C", c28Input())
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(p.create.Dimensions)
	jsonEqual(t, body, `[
		{"age":{"ageRanges":[{"minAge":25,"maxAge":34}],"includeUndetermined":false}},
		{"audienceSegments":{"segments":[
			{"userList":{"userList":"customers/1234567890/userLists/1"}},
			{"userInterest":{"userInterestCategory":"customers/1234567890/userInterests/7"}},
			{"userInterest":{"userInterestCategory":"`+c28Interest+`"}},
			{"lifeEvent":{"lifeEvent":"`+c28Life+`"}},
			{"detailedDemographic":{"detailedDemographic":"`+c28Detailed+`"}}]}}]`)
	if !strings.Contains(p.summary, "4 Google segment(s)") {
		t.Errorf("summary = %q, want the Google segment count", p.summary)
	}
	// Alone: an Audience of Google segments only is a valid Audience.
	in := c28Input()
	in.DemandGenDemographics = &DemandGenDemographics{LifeEvents: []string{c28Life}}
	if _, err := validateDemandGenDemographics(campaignKindDemandGen, "1234567890", "C", in); err != nil {
		t.Errorf("a life event alone: %v", err)
	}
}

// Off, any of the three is refused naming the flag; the per-group Demographics take the same rule.
func TestValidateDemandGenDemographics_GoogleSegmentsFlagOff(t *testing.T) {
	for _, d := range []*DemandGenDemographics{
		{UserInterests: []string{c28Interest}},
		{LifeEvents: []string{c28Life}},
		{DetailedDemographics: []string{c28Detailed}},
	} {
		in := demandGenInput()
		in.DemandGenDemographics = d
		if _, err := validateDemandGenDemographics(campaignKindDemandGen, "1234567890", "C", in); err == nil ||
			!strings.Contains(err.Error(), "GOOGLE_ADS_DG_AUDIENCE_SEGMENTS_ENABLED") {
			t.Errorf("%+v: err = %v, want the flag refusal", d, err)
		}
	}
	in := demandGenInput()
	in.DemandGenAdGroups = []DemandGenAdGroup{{Name: "A", Demographics: &DemandGenDemographics{LifeEvents: []string{c28Life}}}}
	err := validateDemandGenGroupDemographics("1234567890", "C", in, []demandGenGroupPlan{{name: "C | A"}})
	if err == nil || !strings.Contains(err.Error(), "GOOGLE_ADS_DG_AUDIENCE_SEGMENTS_ENABLED") {
		t.Errorf("group: err = %v, want the flag refusal", err)
	}
	in.DemandGenAudienceSegments = true
	groups := []demandGenGroupPlan{{name: "C | A"}}
	if err := validateDemandGenGroupDemographics("1234567890", "C", in, groups); err != nil || groups[0].demographics == nil {
		t.Errorf("group, flag on: err = %v, plan = %v", err, groups[0].demographics)
	}
}

// Shape, account, canonical id and the cap over every kind.
func TestValidateDemandGenDemographics_GoogleSegmentRefusals(t *testing.T) {
	many := make([]string, 0, maxAudienceSegments)
	for i := 1; i <= maxAudienceSegments; i++ {
		many = append(many, "customers/1234567890/userLists/"+strconv.Itoa(i))
	}
	for name, tc := range map[string]struct {
		d    DemandGenDemographics
		want string
	}{
		"wrong collection": {DemandGenDemographics{LifeEvents: []string{c28Interest}}, "belongs in DemandGenDemographics.UserInterests"},
		"bad shape":        {DemandGenDemographics{LifeEvents: []string{"lifeEvents/22"}}, "not a customers/<id>/lifeEvents/<id>"},
		"foreign account":  {DemandGenDemographics{UserInterests: []string{"customers/999/userInterests/1"}}, `is on customer "999"`},
		"leading zero":     {DemandGenDemographics{DetailedDemographics: []string{"customers/1234567890/detailedDemographics/031"}}, "canonical"},
		"over the cap":     {DemandGenDemographics{AudienceSegments: many, LifeEvents: []string{c28Life}}, "more than the 20"},
	} {
		in := demandGenInput()
		in.DemandGenAudienceSegments = true
		d := tc.d
		in.DemandGenDemographics = &d
		if _, err := validateDemandGenDemographics(campaignKindDemandGen, "1234567890", "C", in); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	// Twenty user lists with no C28 kind are judged as before.
	in := demandGenInput()
	in.DemandGenDemographics = &DemandGenDemographics{AudienceSegments: many, CustomAudiences: []string{"customers/1234567890/customAudiences/5"}}
	if _, err := validateDemandGenDemographics(campaignKindDemandGen, "1234567890", "C", in); err != nil {
		t.Errorf("user lists and a custom audience without C28 kinds: %v", err)
	}
}

// Reuse compares the new arms: the same segments in another order match, a missing or
// different one does not.
func TestSameAudienceDimensions_GoogleSegments(t *testing.T) {
	in := c28Input()
	in.DemandGenDemographics = &DemandGenDemographics{UserInterests: []string{c28Interest}, LifeEvents: []string{c28Life}, DetailedDemographics: []string{c28Detailed}}
	p, err := validateDemandGenDemographics(campaignKindDemandGen, "1234567890", "C", in)
	if err != nil {
		t.Fatal(err)
	}
	ui := `{"userInterest":{"userInterestCategory":"` + c28Interest + `"}}`
	le := `{"lifeEvent":{"lifeEvent":"` + c28Life + `"}}`
	dd := `{"detailedDemographic":{"detailedDemographic":"` + c28Detailed + `"}}`
	for name, tc := range map[string]struct {
		segs string
		same bool
	}{
		"same, reordered":     {dd + "," + ui + "," + le, true},
		"life event missing":  {dd + "," + ui, false},
		"another life event":  {dd + "," + ui + `,{"lifeEvent":{"lifeEvent":"customers/1234567890/lifeEvents/23"}}`, false},
		"a user list instead": {dd + "," + ui + `,{"userList":{"userList":"` + c28Life + `"}}`, false},
	} {
		got := json.RawMessage(`{"audienceSegments":{"segments":[` + tc.segs + `]}}`)
		if same := sameAudienceDimensions([]json.RawMessage{got}, p.create.Dimensions); same != tc.same {
			t.Errorf("%s: same = %v, want %v", name, same, tc.same)
		}
	}
}

// Two segments of one C28 kind read back in the other order are the same Audience: segmentKey
// orders each kind by its resource name.
func TestSameAudienceDimensions_GoogleSegmentsOfOneKindReordered(t *testing.T) {
	for _, d := range []*DemandGenDemographics{
		{UserInterests: []string{c28Interest, "customers/1234567890/userInterests/7"}},
		{LifeEvents: []string{c28Life, "customers/1234567890/lifeEvents/5"}},
		{DetailedDemographics: []string{c28Detailed, "customers/1234567890/detailedDemographics/4"}},
	} {
		in := c28Input()
		in.DemandGenDemographics = d
		p, err := validateDemandGenDemographics(campaignKindDemandGen, "1234567890", "C", in)
		if err != nil {
			t.Fatal(err)
		}
		segs := p.create.Dimensions[0].AudienceSegments.Segments
		reversed := []audienceSegment{segs[1], segs[0]}
		body, _ := json.Marshal(audienceDimension{AudienceSegments: &audienceSegmentsDimension{Segments: reversed}})
		if !sameAudienceDimensions([]json.RawMessage{body}, p.create.Dimensions) {
			t.Errorf("%+v read back reordered must match", d)
		}
	}
}

// A per-kind list over the cap and a blank entry are refused with their own reasons, and a user
// interest put in CustomAudiences is pointed at UserInterests.
func TestValidateDemandGenDemographics_GoogleSegmentListRules(t *testing.T) {
	over := make([]string, maxAudienceSegments+1)
	for i := range over {
		over[i] = "customers/1234567890/lifeEvents/" + strconv.Itoa(i+1)
	}
	for name, tc := range map[string]struct {
		d    DemandGenDemographics
		want string
	}{
		"list over the cap":  {DemandGenDemographics{LifeEvents: over}, "at most 20 DemandGenDemographics.LifeEvents entries"},
		"blank entry":        {DemandGenDemographics{UserInterests: []string{"  "}}, "entry must not be empty"},
		"interest in custom": {DemandGenDemographics{CustomAudiences: []string{c28Interest}}, "move it to DemandGenDemographics.UserInterests"},
	} {
		in := demandGenInput()
		in.DemandGenAudienceSegments = true
		d := tc.d
		in.DemandGenDemographics = &d
		if _, err := validateDemandGenDemographics(campaignKindDemandGen, "1234567890", "C", in); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}
