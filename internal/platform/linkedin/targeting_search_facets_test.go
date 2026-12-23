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

// The search-based facets (#1015): schools, degrees, fieldsOfStudy, titlesPast, employersPast and
// followedCompanies.

// TestValidateTargeting_SearchFacets pins the value shapes, that each may be excluded, and that
// titlesPast and employersPast carry the titles and employers combination rules.
func TestValidateTargeting_SearchFacets(t *testing.T) {
	inc := func(clauses ...map[string][]string) *Targeting { return &Targeting{Include: clauses} }
	for _, tc := range []struct {
		name string
		in   *Targeting
		want string // "" = accepted
	}{
		{"every facet", inc(map[string][]string{
			FacetSchools: {"urn:li:organization:1035"}, FacetDegrees: {"urn:li:degree:700"}, FacetFieldsOfStudy: {"urn:li:fieldOfStudy:100275"},
			FacetTitlesPast: {"urn:li:title:4"}, FacetEmployersPast: {"urn:li:organization:2"}, FacetFollowedCompanies: {"urn:li:organization:3"},
		}), ""},
		{"each excluded", &Targeting{Include: []map[string][]string{{"skills": {"urn:li:skill:1"}}}, Exclude: map[string][]string{
			FacetSchools: {"urn:li:organization:1035"}, FacetDegrees: {"urn:li:degree:700"}, FacetFieldsOfStudy: {"urn:li:fieldOfStudy:1"},
			FacetTitlesPast: {"urn:li:title:4"}, FacetEmployersPast: {"urn:li:organization:2"}, FacetFollowedCompanies: {"urn:li:organization:3"},
		}}, ""},
		{"school as a company URN", inc(map[string][]string{FacetSchools: {"urn:li:company:1035"}}), "is not urn:li:organization:<id>"},
		{"field of study shape", inc(map[string][]string{FacetFieldsOfStudy: {"urn:li:fieldsOfStudy:1"}}), "is not urn:li:fieldOfStudy:<id>"},
		{"followed company in both", &Targeting{Include: []map[string][]string{{FacetFollowedCompanies: {"urn:li:organization:3"}}}, Exclude: map[string][]string{FacetFollowedCompanies: {"urn:li:organization:3"}}}, "both included and excluded"},
		{"past titles with job functions", inc(map[string][]string{FacetTitlesPast: {"urn:li:title:4"}}, map[string][]string{"jobFunctions": {"urn:li:function:8"}}), "included titlesPast together with included seniorities or jobFunctions"},
		{"past employers with industries", inc(map[string][]string{FacetEmployersPast: {"urn:li:organization:2"}}, map[string][]string{"industries": {"urn:li:industry:4"}}), "included employersPast together with included industries or staffCountRanges"},
		{"past titles excluded with seniorities", &Targeting{Include: []map[string][]string{{"seniorities": {"urn:li:seniority:3"}}}, Exclude: map[string][]string{FacetTitlesPast: {"urn:li:title:4"}}}, ""},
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

// With the gate off (searchFacets false) every search-based facet is unknown, on a create and on an
// update, and the accepted list does not offer them; on, both accept them.
func TestSearchFacets_GatedByScope(t *testing.T) {
	for _, k := range SearchTargetingFacetKeys() {
		t.Run(k, func(t *testing.T) {
			v := map[string]string{FacetDegrees: "urn:li:degree:700", FacetFieldsOfStudy: "urn:li:fieldOfStudy:1", FacetTitlesPast: "urn:li:title:4"}[k]
			if v == "" {
				v = "urn:li:organization:1035"
			}
			in := &Targeting{Include: []map[string][]string{{k: {v}}}}
			_, cerr := ValidateCreateTargeting(in, nil, true, false, false)
			_, uerr := PrepareGatedTargetingUpdate(in, []string{"urn:li:geo:1"}, nil, false, false)
			// The ungated entry point fails closed.
			_, derr := PrepareTargetingUpdate(in, []string{"urn:li:geo:1"}, nil)
			for name, err := range map[string]error{"create": cerr, "update": uerr, "default update": derr} {
				if !errors.Is(err, ErrTargetingInvalid) || !strings.Contains(err.Error(), "unknown facet") {
					t.Fatalf("%s: got %v, want an unknown facet refusal", name, err)
				}
				accepted := err.Error()[strings.Index(err.Error(), "accepted:"):]
				for _, gated := range SearchTargetingFacetKeys() {
					if slices.Contains(strings.Split(strings.TrimPrefix(accepted, "accepted: "), ", "), gated) {
						t.Errorf("%s: refusal %q offers gated facet %s", name, err, gated)
					}
				}
			}
			if _, err := ValidateCreateTargeting(in, nil, false, true, false); err != nil {
				t.Errorf("create with the gate on: %v", err)
			}
			if _, err := PrepareGatedTargetingUpdate(in, []string{"urn:li:geo:1"}, nil, true, false); err != nil {
				t.Errorf("update with the gate on: %v", err)
			}
		})
	}
}

// TestSearchFacets_ReachTheWire pins the facet URN each is sent under.
func TestSearchFacets_ReachTheWire(t *testing.T) {
	in := &Targeting{Include: []map[string][]string{
		{FacetSchools: {"urn:li:organization:1035"}},
		{FacetDegrees: {"urn:li:degree:700"}},
	}, Exclude: map[string][]string{FacetEmployersPast: {"urn:li:organization:2"}}}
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
		`{"or":{"urn:li:adTargetingFacet:schools":["urn:li:organization:1035"]}}`,
		`{"or":{"urn:li:adTargetingFacet:degrees":["urn:li:degree:700"]}}`,
		`"urn:li:adTargetingFacet:employersPast":["urn:li:organization:2"]`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("criteria %s lacks %s", b, want)
		}
	}
}

func TestSearchTargetingFacetsUsed(t *testing.T) {
	if got := SearchTargetingFacetsUsed(nil); got != nil {
		t.Errorf("nil targeting = %v", got)
	}
	if got := SearchTargetingFacetsUsed(&Targeting{Include: []map[string][]string{{"skills": {"urn:li:skill:1"}}}}); got != nil {
		t.Errorf("no gated facet = %v", got)
	}
	both := &Targeting{
		Include: []map[string][]string{{FacetSchools: {"urn:li:organization:1"}}, {FacetSchools: {"urn:li:organization:2"}, "skills": {"urn:li:skill:1"}}},
		Exclude: map[string][]string{FacetTitlesPast: {"urn:li:title:1"}},
	}
	if got := SearchTargetingFacetsUsed(both); !slices.Equal(got, []string{FacetSchools, FacetTitlesPast}) {
		t.Errorf("SearchTargetingFacetsUsed = %v", got)
	}
	want := []string{FacetDegrees, FacetEmployersPast, FacetFieldsOfStudy, FacetFollowedCompanies, FacetSchools, FacetTitlesPast}
	if got := SearchTargetingFacetKeys(); !slices.Equal(got, want) {
		t.Errorf("SearchTargetingFacetKeys = %v, want %v", got, want)
	}
}
