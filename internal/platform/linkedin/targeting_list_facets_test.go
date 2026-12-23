// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// The list-based facets (#1047): memberBehaviors, buyerGroups, companyCategory and growthRate.

func listFacetValue(k string) string {
	return map[string]string{
		FacetMemberBehaviors: "urn:li:memberBehavior:2",
		FacetBuyerGroups:     "urn:li:standardizedProductCategory:1031",
		FacetCompanyCategory: "urn:li:organizationRankingList:1",
		FacetGrowthRate:      "urn:li:growthRate:(3,10)",
	}[k]
}

// TestValidateTargeting_ListFacets pins the value shapes and that each may be excluded.
func TestValidateTargeting_ListFacets(t *testing.T) {
	inc := func(clauses ...map[string][]string) *Targeting { return &Targeting{Include: clauses} }
	all := map[string][]string{}
	for _, k := range ListTargetingFacetKeys() {
		all[k] = []string{listFacetValue(k)}
	}
	for _, tc := range []struct {
		name string
		in   *Targeting
		want string // "" = accepted
	}{
		{"every facet", inc(all), ""},
		{"each excluded", &Targeting{Include: []map[string][]string{{"skills": {"urn:li:skill:1"}}}, Exclude: all}, ""},
		{"every growth rate", inc(map[string][]string{FacetGrowthRate: growthRateValues}), ""},
		{"growth rate not LinkedIn's", inc(map[string][]string{FacetGrowthRate: {"urn:li:growthRate:(3,11)"}}), "is not one of LinkedIn's growthRate values"},
		{"member behavior shape", inc(map[string][]string{FacetMemberBehaviors: {"urn:li:memberBehaviour:2"}}), "is not urn:li:memberBehavior:<id>"},
		{"buyer group shape", inc(map[string][]string{FacetBuyerGroups: {"urn:li:buyerGroup:1031"}}), "is not urn:li:standardizedProductCategory:<id>"},
		{"company category shape", inc(map[string][]string{FacetCompanyCategory: {"urn:li:organization:1"}}), "is not urn:li:organizationRankingList:<id>"},
		{"in both", &Targeting{Include: []map[string][]string{{FacetCompanyCategory: {"urn:li:organizationRankingList:1"}}}, Exclude: map[string][]string{FacetCompanyCategory: {"urn:li:organizationRankingList:1"}}}, "both included and excluded"},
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

// With the gate off (listFacets false) every list facet is unknown, on a create and on an update,
// and the accepted list does not offer them; on, both accept them, and the search gate alone does
// not.
func TestListFacets_GatedByScope(t *testing.T) {
	for _, k := range ListTargetingFacetKeys() {
		t.Run(k, func(t *testing.T) {
			in := &Targeting{Include: []map[string][]string{{k: {listFacetValue(k)}}}}
			_, cerr := ValidateCreateTargeting(in, nil, true, true, false)
			_, uerr := PrepareGatedTargetingUpdate(in, []string{"urn:li:geo:1"}, nil, true, false)
			_, derr := PrepareTargetingUpdate(in, []string{"urn:li:geo:1"}, nil)
			for name, err := range map[string]error{"create": cerr, "update": uerr, "default update": derr} {
				if !errors.Is(err, ErrTargetingInvalid) || !strings.Contains(err.Error(), "unknown facet") {
					t.Fatalf("%s: got %v, want an unknown facet refusal", name, err)
				}
				accepted := strings.Split(strings.TrimPrefix(err.Error()[strings.Index(err.Error(), "accepted:"):], "accepted: "), ", ")
				for _, gated := range ListTargetingFacetKeys() {
					if slices.Contains(accepted, gated) {
						t.Errorf("%s: refusal %q offers gated facet %s", name, err, gated)
					}
				}
			}
			if _, err := ValidateCreateTargeting(in, nil, false, false, true); err != nil {
				t.Errorf("create with the gate on: %v", err)
			}
			u, err := PrepareGatedTargetingUpdate(in, []string{"urn:li:geo:1"}, nil, false, true)
			if err != nil || !u.ListFacets {
				t.Errorf("update with the gate on: %v (ListFacets %v)", err, u != nil && u.ListFacets)
			}
		})
	}
}

// TestListFacets_ReachTheWire pins the facet URN each is sent under.
func TestListFacets_ReachTheWire(t *testing.T) {
	in := &Targeting{Include: []map[string][]string{
		{FacetMemberBehaviors: {"urn:li:memberBehavior:2"}},
		{FacetGrowthRate: {"urn:li:growthRate:(20,2147483647)"}},
	}, Exclude: map[string][]string{FacetBuyerGroups: {"urn:li:standardizedProductCategory:1031"}}}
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
		`{"or":{"urn:li:adTargetingFacet:memberBehaviors":["urn:li:memberBehavior:2"]}}`,
		`{"or":{"urn:li:adTargetingFacet:growthRate":["urn:li:growthRate:(20,2147483647)"]}}`,
		`"urn:li:adTargetingFacet:buyerGroups":["urn:li:standardizedProductCategory:1031"]`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("criteria %s lacks %s", b, want)
		}
	}
}

func TestListTargetingFacetKeysAndUsed(t *testing.T) {
	want := []string{FacetBuyerGroups, FacetCompanyCategory, FacetGrowthRate, FacetMemberBehaviors}
	if got := ListTargetingFacetKeys(); !slices.Equal(got, want) {
		t.Errorf("ListTargetingFacetKeys = %v, want %v", got, want)
	}
	tg := &Targeting{Include: []map[string][]string{{FacetGrowthRate: {"urn:li:growthRate:(0,3)"}, "skills": {"urn:li:skill:1"}}},
		Exclude: map[string][]string{FacetMemberBehaviors: {"urn:li:memberBehavior:2"}}}
	if got := ListTargetingFacetsUsed(tg); !slices.Equal(got, []string{FacetGrowthRate, FacetMemberBehaviors}) {
		t.Errorf("ListTargetingFacetsUsed = %v", got)
	}
	if got := ListTargetingFacetsUsed(nil); got != nil {
		t.Errorf("nil targeting = %v", got)
	}
}

// TestListTargetingEntities_RequestAndFilter pins the adTargetingFacet finder request and that
// only usable entries are kept, in LinkedIn's order, de-duplicated.
func TestListTargetingEntities_RequestAndFilter(t *testing.T) {
	var gotQuery atomic.Value
	body := `{"elements":[
		{"urn":"urn:li:standardizedProductCategory:1031","facetUrn":"urn:li:adTargetingFacet:buyerGroups","isTargetable":true,"name":"Customer Support Software"},
		{"urn":"urn:li:standardizedProductCategory:1127","isTargetable":false,"name":"Not targetable"},
		{"urn":"urn:li:standardizedProductCategory:1396","name":"Human Resources Software"},
		{"urn":"urn:li:standardizedProductCategory:1031","name":"Duplicate"},
		{"urn":"urn:li:buyerGroup:9","name":"Wrong shape"},
		{"urn":"urn:li:standardizedProductCategory:1397","name":"  "}
	],"paging":{"count":2147483647,"start":0,"total":56,"links":[]}}`
	srv, _ := typeaheadServer(t, http.StatusOK, body, &gotQuery)
	c := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv.URL))
	got, dropped, err := c.ListTargetingEntities(context.Background(), FacetBuyerGroups)
	if err != nil {
		t.Fatalf("ListTargetingEntities: %v", err)
	}
	if q, _ := gotQuery.Load().(string); q != "facet=urn%3Ali%3AadTargetingFacet%3AbuyerGroups&q=adTargetingFacet&queryVersion=QUERY_USES_URNS" {
		t.Errorf("query = %q", q)
	}
	want := []TargetingEntity{{URN: "urn:li:standardizedProductCategory:1031", Name: "Customer Support Software"}, {URN: "urn:li:standardizedProductCategory:1396", Name: "Human Resources Software"}}
	if !slices.Equal(got, want) || dropped != 3 {
		t.Errorf("got %v dropped %d, want %v dropped 3", got, dropped, want)
	}

	// growthRate is an enum facet: only LinkedIn's five ranges are kept.
	srv2, _ := typeaheadServer(t, http.StatusOK, `{"elements":[{"urn":"urn:li:growthRate:(0,3)","name":"0% - 3%"},{"urn":"urn:li:growthRate:(0,4)","name":"odd"}]}`, nil)
	c2 := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv2.URL))
	got, dropped, err = c2.ListTargetingEntities(context.Background(), FacetGrowthRate)
	if err != nil || len(got) != 1 || got[0].URN != "urn:li:growthRate:(0,3)" || dropped != 1 {
		t.Errorf("growthRate: got %v dropped %d err %v", got, dropped, err)
	}
}

func TestListTargetingEntities_RefusesBeforeAnyRequest(t *testing.T) {
	srv, calls := typeaheadServer(t, http.StatusOK, `{"elements":[]}`, nil)
	c := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv.URL))
	for _, f := range []string{"skills", "revenue", "seniorities", ""} {
		if _, _, err := c.ListTargetingEntities(context.Background(), f); !errors.Is(err, ErrTypeaheadInvalid) {
			t.Errorf("facet %q: err = %v, want ErrTypeaheadInvalid", f, err)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d request(s) sent", n)
	}
	// A 2xx with no elements field is an error, not an empty list.
	srv2, _ := typeaheadServer(t, http.StatusOK, `{}`, nil)
	c2 := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv2.URL))
	if _, _, err := c2.ListTargetingEntities(context.Background(), FacetMemberBehaviors); err == nil {
		t.Error("a response with no elements was accepted")
	}
}

// Entries past maxListedEntities are cut and counted, never silently.
func TestListTargetingEntities_CapIsCounted(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"elements":[`)
	for i := range maxListedEntities + 3 {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"urn":"urn:li:memberBehavior:%d","name":"b%d"}`, i+1, i+1)
	}
	b.WriteString(`]}`)
	srv, _ := typeaheadServer(t, http.StatusOK, b.String(), nil)
	c := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv.URL))
	got, dropped, err := c.ListTargetingEntities(context.Background(), FacetMemberBehaviors)
	if err != nil || len(got) != maxListedEntities || dropped != 3 {
		t.Fatalf("got %d entries, dropped %d, err %v; want %d and 3", len(got), dropped, err, maxListedEntities)
	}
}
