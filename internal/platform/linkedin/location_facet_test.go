// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestValidateLocationFacet(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", FacetLocations},
		{FacetLocations, FacetLocations},
		{FacetProfileLocations, FacetProfileLocations},
	} {
		if got, err := ValidateLocationFacet(tc.in); err != nil || got != tc.want {
			t.Errorf("ValidateLocationFacet(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"ProfileLocations", "permanent", "locations,profileLocations", " locations"} {
		if _, err := ValidateLocationFacet(bad); !errors.Is(err, ErrLocationFacetInvalid) {
			t.Errorf("ValidateLocationFacet(%q) = %v, want ErrLocationFacetInvalid", bad, err)
		}
	}
}

// geoFacets returns, for a built targetingCriteria, the facet keys of its first include.and clause
// and whether either location facet appears anywhere else in it.
func geoFacets(t *testing.T, crit map[string]any) (first []string, elsewhere bool) {
	t.Helper()
	raw, err := json.Marshal(crit)
	if err != nil {
		t.Fatal(err)
	}
	var tc struct {
		TargetingCriteria struct {
			Include struct {
				And []struct {
					Or map[string][]string `json:"or"`
				} `json:"and"`
			} `json:"include"`
		} `json:"targetingCriteria"`
	}
	if err := json.Unmarshal(raw, &tc); err != nil {
		t.Fatal(err)
	}
	and := tc.TargetingCriteria.Include.And
	if len(and) == 0 {
		t.Fatalf("no include.and in %s", raw)
	}
	for k := range and[0].Or {
		first = append(first, k)
	}
	for _, clause := range and[1:] {
		for k := range clause.Or {
			if strings.HasSuffix(k, ":locations") || strings.HasSuffix(k, ":profileLocations") {
				elsewhere = true
			}
		}
	}
	return first, elsewhere
}

// TestLocationFacet_BothBuilders pins #837 on the profile and the custom builders: the geo clause is
// sent under exactly the chosen facet, the default is locations, and the URNs are the same.
func TestLocationFacet_BothBuilders(t *testing.T) {
	c := NewClient(Credentials{AccessToken: "t"}, testConfig())
	geo := []string{"urn:li:geo:103644278"}
	for _, tc := range []struct{ facet, wantKey string }{
		{"", "urn:li:adTargetingFacet:locations"},
		{FacetLocations, "urn:li:adTargetingFacet:locations"},
		{FacetProfileLocations, "urn:li:adTargetingFacet:profileLocations"},
	} {
		profile, err := c.buildTargetingCriteria("cloud-native", geo, nil, tc.facet)
		if err != nil {
			t.Fatal(err)
		}
		custom, err := c.buildCustomTargetingCriteria(&Targeting{Include: []map[string][]string{skills("17")}}, geo, tc.facet)
		if err != nil {
			t.Fatal(err)
		}
		for name, crit := range map[string]map[string]any{"profile": profile, "custom": custom} {
			first, elsewhere := geoFacets(t, crit)
			if len(first) != 1 || first[0] != tc.wantKey || elsewhere {
				t.Errorf("%s facet %q: geo clause keys %v (location facet elsewhere %v), want exactly %s", name, tc.facet, first, elsewhere, tc.wantKey)
			}
		}
	}
}

// TestValidateTargeting_RefusesLocationFacetsInClauses: locations come from geoTargets, so a clause
// naming either location facet is refused with a sentence that says where they go (#837).
func TestValidateTargeting_RefusesLocationFacetsInClauses(t *testing.T) {
	for _, key := range []string{FacetLocations, FacetProfileLocations} {
		_, err := ValidateTargeting(&Targeting{Include: []map[string][]string{{key: {"urn:li:geo:103644278"}}}}, nil)
		if !errors.Is(err, ErrTargetingInvalid) || !strings.Contains(err.Error(), "locations come from geoTargets") {
			t.Errorf("include %s: %v, want the geoTargets refusal", key, err)
		}
	}
}

// TestUpdateCampaignTargeting_KeepsTheLocationFacet: an update of a permanent-only campaign sends
// its locations under profileLocations, and an unknown facet is refused before any request.
func TestUpdateCampaignTargeting_KeepsTheLocationFacet(t *testing.T) {
	s, c := newLeverStub(t)
	u, err := PrepareTargetingUpdate(&Targeting{Include: []map[string][]string{skills("17")}}, []string{"urn:li:geo:103644278"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	u.LocationFacet = FacetProfileLocations
	if err := c.UpdateCampaignTargeting(context.Background(), "777", u); err != nil {
		t.Fatalf("UpdateCampaignTargeting: %v", err)
	}
	reqs := s.requests()
	if len(reqs) != 1 || !strings.Contains(reqs[0].Body, `"urn:li:adTargetingFacet:profileLocations":["urn:li:geo:103644278"]`) ||
		strings.Contains(reqs[0].Body, "adTargetingFacet:locations") {
		t.Fatalf("requests = %+v, want one PARTIAL_UPDATE with profileLocations only", reqs)
	}
	u.LocationFacet = "permanent"
	if err := c.UpdateCampaignTargeting(context.Background(), "777", u); !errors.Is(err, ErrTargetingInvalid) {
		t.Fatalf("unknown facet = %v, want ErrTargetingInvalid", err)
	}
	if n := len(s.requests()); n != 1 {
		t.Errorf("%d requests, want no second request for the refused facet", n)
	}
}
