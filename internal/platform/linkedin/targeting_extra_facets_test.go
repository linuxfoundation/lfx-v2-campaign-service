// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

// The create-only facets (#975): ageRanges, genders and yearsOfExperienceRanges.

// TestValidateTargeting_ExtraFacets pins the value rules: the fixed value sets, ageRanges and
// genders include-only, at most two yearsOfExperienceRanges values.
func TestValidateTargeting_ExtraFacets(t *testing.T) {
	inc := func(k string, v ...string) *Targeting {
		return &Targeting{Include: []map[string][]string{{k: v}}}
	}
	for _, tc := range []struct {
		name string
		in   *Targeting
		want string // "" = accepted
	}{
		{"every age range", inc(FacetAgeRanges, ageRangeValues...), ""},
		{"both genders", inc(FacetGenders, genderValues...), ""},
		{"years lower and upper", inc(FacetYearsOfExperienceRanges, "urn:li:yearsOfExperience:3", "urn:li:yearsOfExperience:12"), ""},
		{"years excluded", &Targeting{Include: []map[string][]string{{"skills": {"urn:li:skill:1"}}}, Exclude: map[string][]string{FacetYearsOfExperienceRanges: {"urn:li:yearsOfExperience:1"}}}, ""},
		{"age range not LinkedIn's", inc(FacetAgeRanges, "urn:li:ageRange:(18,30)"), "is not one of LinkedIn's ageRange values"},
		{"gender in lower case", inc(FacetGenders, "urn:li:gender:female"), "is not urn:li:gender:FEMALE or urn:li:gender:MALE"},
		{"years out of range", inc(FacetYearsOfExperienceRanges, "urn:li:yearsOfExperience:13"), "is not urn:li:yearsOfExperience:<1 to 12>"},
		{"repeated years value, include", inc(FacetYearsOfExperienceRanges, "urn:li:yearsOfExperience:3", "urn:li:yearsOfExperience:3"), "repeats"},
		{"repeated years value, exclude", &Targeting{Include: []map[string][]string{{"skills": {"urn:li:skill:1"}}}, Exclude: map[string][]string{FacetYearsOfExperienceRanges: {"urn:li:yearsOfExperience:3", "urn:li:yearsOfExperience:3"}}}, "repeats"},
		{"three years values", inc(FacetYearsOfExperienceRanges, "urn:li:yearsOfExperience:1", "urn:li:yearsOfExperience:2", "urn:li:yearsOfExperience:3"), "more than 2 distinct values"},
		{"age excluded", &Targeting{Include: []map[string][]string{{"skills": {"urn:li:skill:1"}}}, Exclude: map[string][]string{FacetAgeRanges: {"urn:li:ageRange:(18,24)"}}}, "accepts ageRanges only under include"},
		{"gender excluded", &Targeting{Include: []map[string][]string{{"skills": {"urn:li:skill:1"}}}, Exclude: map[string][]string{FacetGenders: {"urn:li:gender:MALE"}}}, "accepts genders only under include"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateTargeting(tc.in, nil)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrTargetingInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want a refusal containing %q", err, tc.want)
			}
		})
	}
}

// TestExtraFacets_ReachTheWire pins the facet URN each is sent under.
func TestExtraFacets_ReachTheWire(t *testing.T) {
	in := &Targeting{Include: []map[string][]string{
		{FacetAgeRanges: {"urn:li:ageRange:(25,34)"}},
		{FacetGenders: {"urn:li:gender:FEMALE"}},
		{FacetYearsOfExperienceRanges: {"urn:li:yearsOfExperience:3"}},
	}}
	out, err := ValidateTargeting(in, nil)
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	c := NewClient(Credentials{AccessToken: "t"}, testConfig())
	crit, err := c.buildCustomTargetingCriteria(out, []string{"urn:li:geo:1"}, "")
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	b, _ := json.Marshal(crit)
	for _, want := range []string{
		`{"or":{"urn:li:adTargetingFacet:ageRanges":["urn:li:ageRange:(25,34)"]}}`,
		`{"or":{"urn:li:adTargetingFacet:genders":["urn:li:gender:FEMALE"]}}`,
		`{"or":{"urn:li:adTargetingFacet:yearsOfExperienceRanges":["urn:li:yearsOfExperience:3"]}}`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("criteria %s lacks %s", b, want)
		}
	}
}

// TestPrepareTargetingUpdate_RefusesExtraFacets pins that the update lever is not extended: each
// create-only facet is an unknown facet there, and the accepted list does not name them.
func TestPrepareTargetingUpdate_RefusesExtraFacets(t *testing.T) {
	for _, k := range ExtraTargetingFacetKeys() {
		t.Run(k, func(t *testing.T) {
			v := map[string]string{FacetAgeRanges: "urn:li:ageRange:(18,24)", FacetGenders: "urn:li:gender:MALE", FacetYearsOfExperienceRanges: "urn:li:yearsOfExperience:2"}[k]
			_, err := PrepareTargetingUpdate(&Targeting{Include: []map[string][]string{{k: {v}}}}, []string{"urn:li:geo:1"}, nil)
			if !errors.Is(err, ErrTargetingInvalid) || !strings.Contains(err.Error(), "unknown facet") {
				t.Fatalf("got %v, want an unknown facet refusal", err)
			}
			for _, extra := range ExtraTargetingFacetKeys() {
				if strings.Contains(err.Error(), extra) && extra != k {
					t.Errorf("refusal %q offers create-only facet %s", err, extra)
				}
			}
		})
	}
}

func TestExtraTargetingFacetsUsed(t *testing.T) {
	if got := ExtraTargetingFacetsUsed(nil); got != nil {
		t.Errorf("nil targeting = %v", got)
	}
	plain := &Targeting{Include: []map[string][]string{{"skills": {"urn:li:skill:1"}}}}
	if got := ExtraTargetingFacetsUsed(plain); got != nil {
		t.Errorf("no extra facet = %v", got)
	}
	both := &Targeting{
		Include: []map[string][]string{{FacetGenders: {"urn:li:gender:MALE"}}, {FacetGenders: {"urn:li:gender:FEMALE"}, "skills": {"urn:li:skill:1"}}},
		Exclude: map[string][]string{FacetYearsOfExperienceRanges: {"urn:li:yearsOfExperience:1"}},
	}
	if got := ExtraTargetingFacetsUsed(both); !slices.Equal(got, []string{FacetGenders, FacetYearsOfExperienceRanges}) {
		t.Errorf("ExtraTargetingFacetsUsed = %v", got)
	}
	if got := ExtraTargetingFacetKeys(); !slices.Equal(got, []string{FacetAgeRanges, FacetGenders, FacetYearsOfExperienceRanges}) {
		t.Errorf("ExtraTargetingFacetKeys = %v", got)
	}
}

// TestValidateTargeting_YearsPairLowestFirst pins that a reversed lower/upper pair is sent lowest
// first, so LinkedIn never sees an inverted range.
func TestValidateTargeting_YearsPairLowestFirst(t *testing.T) {
	in := &Targeting{Include: []map[string][]string{
		{FacetYearsOfExperienceRanges: {"urn:li:yearsOfExperience:12", "urn:li:yearsOfExperience:3"}},
	}}
	out, err := ValidateTargeting(in, nil)
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	got := out.Include[0][FacetYearsOfExperienceRanges]
	if want := []string{"urn:li:yearsOfExperience:3", "urn:li:yearsOfExperience:12"}; !slices.Equal(got, want) {
		t.Errorf("years = %v, want %v", got, want)
	}
}
