// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func planFrom(t *testing.T, cur string, u TargetingUpdate) (*PlannedTargeting, error) {
	t.Helper()
	n, err := NormalizeTargetingUpdate(u)
	if err != nil {
		t.Fatalf("NormalizeTargetingUpdate: %v", err)
	}
	s := &AdSetTargeting{}
	if err := json.Unmarshal([]byte(cur), &s.members); err != nil {
		t.Fatal(err)
	}
	return PlanTargetingUpdate(s, n)
}

func sameJSON(t *testing.T, got any, want string) bool {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(mustJSON(got), &g); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(g, w)
}

// Every member the update does not name goes back as Meta reported it, and an entry that stays
// keeps the object Meta reported.
func TestPlanTargetingUpdate_Merges(t *testing.T) {
	const placements = `"publisher_platforms":["facebook","instagram","threads"],"facebook_positions":["feed","marketplace"],"threads_positions":["threads_stream"],"device_platforms":["mobile"],"future_member":{"a":[2,1]}`
	const geo = `"geo_locations":{"countries":["US"],"location_types":["home","recent"]}`
	for _, tc := range []struct {
		name, cur string
		u         TargetingUpdate
		want      string
		unchanged bool
	}{
		{"ages keep everything else", `{` + geo + `,` + placements + `,"targeting_automation":{"advantage_audience":0,"x":1}}`,
			TargetingUpdate{AgeMin: intp(25), AgeMax: intp(54)},
			`{` + geo + `,` + placements + `,"age_min":25,"age_max":54,"targeting_automation":{"advantage_audience":0,"x":1}}`, false},
		{"a restriction gets an explicit advantage off", `{` + geo + `}`,
			TargetingUpdate{Genders: []string{"female"}},
			`{` + geo + `,"genders":[2],"targeting_automation":{"advantage_audience":0}}`, false},
		{"a location or language is no restriction", `{` + geo + `}`,
			TargetingUpdate{Locales: []int{6}}, `{` + geo + `,"locales":[6]}`, false},
		{"empty lists clear", `{` + geo + `,"locales":[6],"custom_audiences":[{"id":"9","name":"n"}],"flexible_spec":[{"interests":[{"id":"1"}]}],"targeting_automation":{"advantage_audience":0}}`,
			TargetingUpdate{Locales: []int{}, CustomAudiences: []string{}, Interests: []string{}},
			`{` + geo + `,"targeting_automation":{"advantage_audience":0}}`, false},
		{"both genders is everyone", `{` + geo + `,"genders":[1]}`,
			TargetingUpdate{Genders: []string{"male", "female"}}, `{` + geo + `}`, false},
		{"detailed lists keep the entry's other keys", `{` + geo + `,"flexible_spec":[{"interests":[{"id":"1","name":"one"},{"id":"2"}],"industries":[{"id":"7"}]}],"targeting_automation":{"advantage_audience":1}}`,
			TargetingUpdate{Interests: []string{"3", "1"}, Behaviors: []string{"4"}},
			`{` + geo + `,"flexible_spec":[{"interests":[{"id":"3"},{"id":"1","name":"one"}],"behaviors":[{"id":"4"}],"industries":[{"id":"7"}]}],"targeting_automation":{"advantage_audience":1}}`, false},
		{"a kept city keeps its radius", `{"geo_locations":{"cities":[{"key":"8","radius":25,"distance_unit":"mile"}],"location_types":["home"]}}`,
			TargetingUpdate{Countries: []string{"ca"}, Cities: []string{"8", "9"}},
			`{"geo_locations":{"countries":["CA"],"cities":[{"key":"8","radius":25,"distance_unit":"mile"},{"key":"9"}],"location_types":["home"]}}`, false},
		{"held values in another order are no change", `{"geo_locations":{"countries":["US","CA"]},"locales":[6,24],"flexible_spec":[{"interests":[{"id":"1","name":"a"},{"id":"2"}]}],"targeting_automation":{"advantage_audience":0}}`,
			TargetingUpdate{Countries: []string{"CA", "US"}, Locales: []int{24, 6}, Interests: []string{"2", "1"}, AgeMin: intp(18), AdvantageAudience: boolp(false)}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := planFrom(t, tc.cur, tc.u)
			if err != nil {
				t.Fatalf("PlanTargetingUpdate: %v", err)
			}
			if p.Changed == tc.unchanged {
				t.Fatalf("Changed = %v (%s)", p.Changed, mustJSON(p.members))
			}
			if !tc.unchanged && !sameJSON(t, p.members, tc.want) {
				t.Errorf("planned %s\nwant    %s", mustJSON(p.members), tc.want)
			}
		})
	}
}

func TestPlanTargetingUpdate_Refuses(t *testing.T) {
	const us = `"geo_locations":{"countries":["US"]}`
	for _, tc := range []struct {
		name, cur string
		u         TargetingUpdate
		sentinel  error
		says      string
	}{
		{"age against the held maximum", `{` + us + `,"age_max":30}`, TargetingUpdate{AgeMin: intp(40)}, nil, "ageMin 40 is above ageMax 30"},
		{"advantage on over held ages", `{` + us + `,"age_min":30}`, TargetingUpdate{AdvantageAudience: boolp(true)}, nil, "with advantageAudience on"},
		{"ages under a held advantage on", `{` + us + `,"targeting_automation":{"advantage_audience":1}}`, TargetingUpdate{AgeMax: intp(50)}, nil, "with advantageAudience on"},
		{"include an excluded audience", `{` + us + `,"excluded_custom_audiences":[{"id":"9"}]}`, TargetingUpdate{CustomAudiences: []string{"9"}}, nil, "in both"},
		{"no location left", `{` + us + `}`, TargetingUpdate{Countries: []string{}}, nil, "no location"},
		{"narrowed", `{` + us + `,"flexible_spec":[{"interests":[{"id":"1"}]},{"behaviors":[{"id":"2"}]}]}`, TargetingUpdate{Interests: []string{"3"}}, ErrTargetingNarrowed, ""},
		{"detailed outside flexible_spec", `{` + us + `,"interests":[{"id":"1"}]}`, TargetingUpdate{Behaviors: []string{"3"}}, ErrTargetingNarrowed, ""},
		{"other detailed targeting outside flexible_spec", `{` + us + `,"industries":[{"id":"1"}]}`, TargetingUpdate{Interests: []string{"3"}}, ErrTargetingNarrowed, ""},
		{"advantage on over held audiences", `{` + us + `,"custom_audiences":[{"id":"9"}],"targeting_automation":{"advantage_audience":0}}`, TargetingUpdate{AdvantageAudience: boolp(true)}, nil, "send customAudiences"},
		{"postal codes", `{"geo_locations":{"zips":[{"key":"US:94304"}]}}`, TargetingUpdate{Countries: []string{"US"}}, ErrTargetingOtherLocations, ""},
		{"excluded places", `{` + us + `,"excluded_geo_locations":{"regions":[{"key":"3847"}]}}`, TargetingUpdate{Regions: []string{"3847"}}, ErrTargetingOtherLocations, ""},
		{"unreadable excluded places", `{` + us + `,"excluded_geo_locations":"x"}`, TargetingUpdate{Countries: []string{"CA"}}, ErrTargetingUnreadable, ""},
		{"suggested ages", `{` + us + `,"age_range":[25,45]}`, TargetingUpdate{AgeMin: intp(20)}, ErrTargetingUnreadable, ""},
		{"unreadable list", `{` + us + `,"custom_audiences":"x"}`, TargetingUpdate{CustomAudiences: []string{"9"}}, ErrTargetingUnreadable, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := planFrom(t, tc.cur, tc.u)
			var refusal *domain.PreflightRefusal
			if tc.sentinel != nil && !errors.Is(err, tc.sentinel) {
				t.Fatalf("want %v, got %v", tc.sentinel, err)
			}
			if tc.sentinel == nil && (!errors.As(err, &refusal) || !strings.Contains(refusal.Error(), tc.says)) {
				t.Fatalf("want a refusal saying %q, got %v", tc.says, err)
			}
		})
	}
	if _, err := planFrom(t, `{`+us+`,"custom_audiences":[{"id":"9"}]}`, TargetingUpdate{AdvantageAudience: boolp(true), CustomAudiences: []string{"9"}}); err != nil {
		t.Errorf("advantage on with the audiences named: %v", err)
	}
	// A narrowed ad set still takes a change to another member.
	if _, err := planFrom(t, `{`+us+`,"flexible_spec":[{"interests":[{"id":"1"}]},{"behaviors":[{"id":"2"}]}],"targeting_automation":{"advantage_audience":0}}`, TargetingUpdate{AgeMin: intp(30)}); err != nil {
		t.Errorf("ages on a narrowed ad set: %v", err)
	}
}

func TestNormalizeTargetingUpdate_CountriesAreRefusedNotDropped(t *testing.T) {
	for _, bad := range []string{"XX", "KP", "SG", "USA", ""} {
		if _, err := NormalizeTargetingUpdate(TargetingUpdate{Countries: []string{"US", bad}}); err == nil {
			t.Errorf("%q: want a refusal", bad)
		}
	}
	got, err := NormalizeTargetingUpdate(TargetingUpdate{Countries: []string{" us", "US", "de"}, Regions: []string{}})
	if err != nil || !reflect.DeepEqual(got, TargetingUpdate{Countries: []string{"US", "DE"}, Regions: []string{}}) {
		t.Errorf("got %+v, %v", got, err)
	}
}

// Postal codes and excluded places are locations too: a special ad category's countries were declared
// for them, so a change to either must count as one (PlannedTargeting.LocationsChanged).
func TestLocationMembers_CountEveryLocation(t *testing.T) {
	const base = `{"geo_locations":{"countries":["US"],"zips":[{"key":"US:94304"}]},"excluded_geo_locations":{"regions":[{"key":"3847"}],"cities":[{"key":"8"}]},"age_min":18}`
	members := func(s string) map[string]json.RawMessage {
		m := map[string]json.RawMessage{}
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			t.Fatal(err)
		}
		return locationMembers(m)
	}
	for _, tc := range []struct {
		name, old, new string
		want           bool
	}{
		{"postal code", `US:94304`, `US:10001`, true},
		{"excluded region", `3847`, `3848`, true},
		{"excluded city", `"8"`, `"9"`, true},
		{"age", `"age_min":18`, `"age_min":25`, false},
	} {
		got, err := targetingDiffers(members(base), members(strings.Replace(base, tc.old, tc.new, 1)))
		if err != nil || got != tc.want {
			t.Errorf("%s: moved = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
}
