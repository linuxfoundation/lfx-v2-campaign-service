// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

// campaignWithTargetingJSON is a campaign GET response in the shape LinkedIn documents for
// adAccounts/{id}/adCampaigns/{id} ("Create and Manage Campaigns", li-lms-2026-10): a
// targetingCriteria whose location clause sits SECOND (LinkedIn does not promise create's order),
// a profile-style (skills OR groups) clause with an empty groups list, an interfaceLocales clause,
// and staff employers in exclude.
const campaignWithTargetingJSON = `{"id":777,"account":"urn:li:sponsoredAccount:509430019",
 "campaignGroup":"urn:li:sponsoredCampaignGroup:42","name":"KubeCon EU","status":"ACTIVE",
 "locale":{"country":"US","language":"en"},
 "targetingCriteria":{
  "include":{"and":[
   {"or":{"urn:li:adTargetingFacet:skills":["urn:li:skill:17","urn:li:skill:4"],"urn:li:adTargetingFacet:groups":[]}},
   {"or":{"urn:li:adTargetingFacet:profileLocations":["urn:li:geo:103644278","urn:li:geo:101282230"]}},
   {"or":{"urn:li:adTargetingFacet:interfaceLocales":["urn:li:locale:en_US"]}}
  ]},
  "exclude":{"or":{
   "urn:li:adTargetingFacet:employers":["urn:li:organization:208777","urn:li:organization:5"],
   "urn:li:adTargetingFacet:seniorities":["urn:li:seniority:1"]
  }}
 }}`

// The fixture read end to end: GetCampaignSettings keeps the criteria and locale, and the parse
// puts each part where update-campaign-targeting's request expects it.
func TestParseTargetingCriteria_FixtureFromCampaignRead(t *testing.T) {
	stub, c := newLeverStub(t)
	stub.campaignBody = campaignWithTargetingJSON
	settings, err := c.GetCampaignSettings(context.Background(), "777")
	if err != nil {
		t.Fatalf("GetCampaignSettings: %v", err)
	}
	if settings.Locale != "en_US" {
		t.Errorf("Locale = %q, want en_US", settings.Locale)
	}
	got, err := ParseTargetingCriteria(settings.TargetingCriteria)
	if err != nil {
		t.Fatalf("ParseTargetingCriteria: %v", err)
	}
	if got.LocationFacet != FacetProfileLocations || !reflect.DeepEqual(got.GeoURNs, []string{"urn:li:geo:103644278", "urn:li:geo:101282230"}) {
		t.Errorf("location = %s %v", got.LocationFacet, got.GeoURNs)
	}
	wantInclude := []map[string][]string{
		{"skills": {"urn:li:skill:17", "urn:li:skill:4"}},
		{"interfaceLocales": {"urn:li:locale:en_US"}},
	}
	if !reflect.DeepEqual(got.Targeting.Include, wantInclude) {
		t.Errorf("Include = %v, want %v (empty groups dropped, location clause lifted out)", got.Targeting.Include, wantInclude)
	}
	if !reflect.DeepEqual(got.InterfaceLocales, []string{"urn:li:locale:en_US"}) {
		t.Errorf("InterfaceLocales = %v", got.InterfaceLocales)
	}
	stripped := WithoutEmployerExclusions(got.Targeting, []string{"urn:li:company:208777"})
	wantExclude := map[string][]string{"employers": {"urn:li:organization:5"}, "seniorities": {"urn:li:seniority:1"}}
	if !reflect.DeepEqual(stripped.Exclude, wantExclude) {
		t.Errorf("Exclude without staff = %v, want %v (compared by id)", stripped.Exclude, wantExclude)
	}
}

// roundTrip renders criteria the way create and the update send them, reads them back, and
// renders the read again through the update's own preparation: a no-change edit must send exactly
// what LinkedIn already holds.
func roundTrip(t *testing.T, sent map[string]any, exclusions []string) (*CurrentTargeting, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(sent["targetingCriteria"])
	if err != nil {
		t.Fatal(err)
	}
	cur, err := ParseTargetingCriteria(raw)
	if err != nil {
		t.Fatalf("ParseTargetingCriteria(%s): %v", raw, err)
	}
	u, err := PrepareTargetingUpdate(WithoutEmployerExclusions(cur.Targeting, exclusions), cur.GeoURNs, exclusions)
	if err != nil {
		t.Fatalf("PrepareTargetingUpdate refused the read: %v", err)
	}
	again, err := customTargetingCriteria(u.Targeting, u.GeoURNs, u.EmployerExclusions, cur.LocationFacet)
	if err != nil {
		t.Fatal(err)
	}
	return cur, again
}

func jsonEqual(t *testing.T, a, b any) bool {
	t.Helper()
	ja, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	jb, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return string(ja) == string(jb)
}

// A custom targeting (create's linkedInConfig.targeting, or a prior update) round-trips exactly,
// under either location facet.
func TestParseTargetingCriteria_RoundTripsTheUpdatesOwnCriteria(t *testing.T) {
	exclusions := []string{"urn:li:organization:208777"}
	for _, facet := range []string{FacetLocations, FacetProfileLocations} {
		t.Run(facet, func(t *testing.T) {
			targeting := &Targeting{
				Include: []map[string][]string{
					{"skills": {"urn:li:skill:17"}, "groups": {"urn:li:group:3990648"}},
					{"seniorities": {"urn:li:seniority:5", "urn:li:seniority:6"}},
					{"interfaceLocales": {"urn:li:locale:en_US"}},
				},
				Exclude: map[string][]string{"employers": {"urn:li:organization:1337"}, "industries": {"urn:li:industry:4"}},
			}
			geo := []string{"urn:li:geo:103644278"}
			sent, err := customTargetingCriteria(targeting, geo, exclusions, facet)
			if err != nil {
				t.Fatal(err)
			}
			cur, again := roundTrip(t, sent, exclusions)
			if cur.LocationFacet != facet {
				t.Errorf("LocationFacet = %s, want %s", cur.LocationFacet, facet)
			}
			if !reflect.DeepEqual(WithoutEmployerExclusions(cur.Targeting, exclusions), targeting) {
				t.Errorf("read targeting = %+v, want the one sent %+v", cur.Targeting, targeting)
			}
			if !jsonEqual(t, again, sent) {
				t.Errorf("re-sent criteria differ:\n got %v\nwant %v", again, sent)
			}
		})
	}
}

// A profile create (targetingProfile, no linkedInConfig.targeting) reads back as a targeting the
// update accepts: the empty groups list is dropped, and sending it back keeps every clause, adding
// only the interfaceLocales clause every update carries.
func TestParseTargetingCriteria_ProfileCreateIsEditable(t *testing.T) {
	exclusions := []string{"urn:li:organization:208777"}
	c := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{
		DefaultAccountID:   "509430019",
		EmployerExclusions: exclusions,
		TargetingProfiles:  []TargetingProfileConfig{{ID: "cloud-native", Skills: []string{"urn:li:skill:17"}}},
	})
	sent, err := c.buildTargetingCriteria("cloud-native", []string{"urn:li:geo:103644278"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	cur, again := roundTrip(t, sent, exclusions)
	if cur.LocationFacet != FacetLocations || len(cur.Targeting.Include) != 2 || cur.InterfaceLocales != nil {
		t.Fatalf("read = %+v", cur)
	}
	if _, ok := cur.Targeting.Include[0]["groups"]; ok {
		t.Errorf("the empty groups facet must be dropped: %v", cur.Targeting.Include[0])
	}
	and := again["targetingCriteria"].(map[string]any)["include"].(map[string]any)["and"].([]any)
	if len(and) != 4 {
		t.Fatalf("re-sent include.and has %d clauses, want location + 2 read + interfaceLocales", len(and))
	}
	if !jsonEqual(t, sent["targetingCriteria"].(map[string]any)["exclude"], again["targetingCriteria"].(map[string]any)["exclude"]) {
		t.Errorf("exclude changed on the round trip: %v vs %v", sent, again)
	}
}

// A facet this service does not write is returned as read; the update's rules, not the parse,
// say it cannot be sent back.
func TestParseTargetingCriteria_KeepsUnknownFacetsForTheUpdateToRefuse(t *testing.T) {
	raw := `{"include":{"and":[{"or":{"urn:li:adTargetingFacet:locations":["urn:li:geo:1"]}},
	 {"or":{"urn:li:adTargetingFacet:ageRanges":["urn:li:ageRange:(25,34)"]}}]}}`
	cur, err := ParseTargetingCriteria(json.RawMessage(raw))
	if err != nil {
		t.Fatalf("ParseTargetingCriteria: %v", err)
	}
	if got := cur.Targeting.Include[0]["ageRanges"]; len(got) != 1 {
		t.Fatalf("Include = %v, want ageRanges kept", cur.Targeting.Include)
	}
	if _, err := PrepareTargetingUpdate(cur.Targeting, cur.GeoURNs, nil); !errors.Is(err, ErrTargetingInvalid) {
		t.Errorf("PrepareTargetingUpdate = %v, want ErrTargetingInvalid", err)
	}
}

func TestParseTargetingCriteria_RefusesShapesTheUpdateCannotHold(t *testing.T) {
	loc := `{"or":{"urn:li:adTargetingFacet:locations":["urn:li:geo:1"]}}`
	for name, raw := range map[string]string{
		"absent":                 ``,
		"null":                   `null`,
		"not an object":          `[]`,
		"no include":             `{"exclude":{"or":{}}}`,
		"unknown top-level key":  `{"include":{"and":[` + loc + `]},"other":1}`,
		"include.or":             `{"include":{"or":{}}}`,
		"clause without or":      `{"include":{"and":[` + loc + `,{"and":[]}]}}`,
		"no location clause":     `{"include":{"and":[{"or":{"urn:li:adTargetingFacet:skills":["urn:li:skill:1"]}}]}}`,
		"two location clauses":   `{"include":{"and":[` + loc + `,` + loc + `]}}`,
		"location beside skills": `{"include":{"and":[{"or":{"urn:li:adTargetingFacet:locations":["urn:li:geo:1"],"urn:li:adTargetingFacet:skills":["urn:li:skill:1"]}}]}}`,
		"both location facets":   `{"include":{"and":[{"or":{"urn:li:adTargetingFacet:locations":["urn:li:geo:1"],"urn:li:adTargetingFacet:profileLocations":["urn:li:geo:1"]}}]}}`,
		"key not a facet URN":    `{"include":{"and":[` + loc + `,{"or":{"skills":["urn:li:skill:1"]}}]}}`,
		"values not strings":     `{"include":{"and":[` + loc + `,{"or":{"urn:li:adTargetingFacet:skills":[1]}}]}}`,
		"exclude without or":     `{"include":{"and":[` + loc + `]},"exclude":{"and":[]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseTargetingCriteria(json.RawMessage(raw)); !errors.Is(err, ErrTargetingUnreadable) {
				t.Errorf("err = %v, want ErrTargetingUnreadable", err)
			}
		})
	}
}

// The location clause is de-duplicated, so a readback never holds more geo_targets than the
// PATCH's array cap for fewer distinct locations (cs#896 review).
func TestParseTargetingCriteria_DeduplicatesLocations(t *testing.T) {
	raw := `{"include":{"and":[{"or":{"urn:li:adTargetingFacet:locations":["urn:li:geo:1","urn:li:geo:2","urn:li:geo:1"]}},
	 {"or":{"urn:li:adTargetingFacet:skills":["urn:li:skill:1"]}}]}}`
	cur, err := ParseTargetingCriteria(json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cur.GeoURNs, []string{"urn:li:geo:1", "urn:li:geo:2"}) {
		t.Errorf("GeoURNs = %v", cur.GeoURNs)
	}
}

// A padded recorded exclusion still matches the trimmed employer LinkedIn holds (cs#896 review).
func TestWithoutEmployerExclusions_TrimsRecordedValues(t *testing.T) {
	in := &Targeting{Exclude: map[string][]string{"employers": {"urn:li:organization:1111", "urn:li:organization:5"}}}
	got := WithoutEmployerExclusions(in, []string{" urn:li:company:1111 ", "  "})
	if !reflect.DeepEqual(got.Exclude, map[string][]string{"employers": {"urn:li:organization:5"}}) {
		t.Errorf("Exclude = %v", got.Exclude)
	}
}
