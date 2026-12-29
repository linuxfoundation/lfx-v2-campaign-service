// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func TestWithGraphV27_MovesEveryCall(t *testing.T) {
	if c := NewClient(Credentials{}, AccountConfig{}); c.baseURL != "https://graph.facebook.com/v25.0" || c.graphV27 {
		t.Errorf("default client: %s, v27 %t", c.baseURL, c.graphV27)
	}
	if c := NewClient(Credentials{}, AccountConfig{}, WithGraphV27()); c.baseURL != "https://graph.facebook.com/v27.0" || !c.graphV27 {
		t.Errorf("v27 client: %s, v27 %t", c.baseURL, c.graphV27)
	}
}

// On v27.0 the Explore feed an ad set still reports is not sent back; on v25.0 it is, as before.
func TestCheckPlannedTargeting_Explore(t *testing.T) {
	const geo = `"geo_locations":{"countries":["US"]},"publisher_platforms":["facebook","instagram"]`
	for name, tc := range map[string]struct {
		positions, want string // want "" is a refusal
		v25             bool
	}{
		"dropped":           {positions: `["stream","explore","explore_home"]`, want: `["stream","explore_home"]`},
		"none held":         {positions: `["stream"]`, want: `["stream"]`},
		"kept on v25":       {positions: `["stream","explore"]`, want: `["stream","explore"]`, v25: true},
		"the only position": {positions: `["explore"]`},
	} {
		t.Run(name, func(t *testing.T) {
			cur := &AdSetTargeting{}
			if err := json.Unmarshal([]byte(`{`+geo+`,"instagram_positions":`+tc.positions+`}`), &cur.members); err != nil {
				t.Fatal(err)
			}
			u := TargetingUpdate{AgeMin: intp(25)}
			planned, err := PlanTargetingUpdate(cur, u)
			if err != nil {
				t.Fatal(err)
			}
			opts := []Option{WithGraphV27()}
			if tc.v25 {
				opts = nil
			}
			// Ages alone need no lookup, so no request is made.
			err = NewClient(Credentials{}, AccountConfig{}, opts...).CheckPlannedTargeting(context.Background(), "act_1", cur, planned, u, nil, nil)
			if tc.want == "" {
				if _, refused := domain.AsPreflightRefusal(err); !refused {
					t.Errorf("err = %v, want a refusal", err)
				}
				return
			}
			if err != nil || !sameJSON(t, planned.members["instagram_positions"], tc.want) {
				t.Errorf("positions = %s, %v, want %s", planned.members["instagram_positions"], err, tc.want)
			}
			if !sameJSON(t, cur.members["instagram_positions"], tc.positions) {
				t.Errorf("the targeting read was changed: %s", cur.members["instagram_positions"])
			}
		})
	}
	planned := &PlannedTargeting{members: map[string]json.RawMessage{"instagram_positions": json.RawMessage(`{}`)}}
	if err := planned.dropExplore(); !errors.Is(err, ErrTargetingUnreadable) {
		t.Errorf("unreadable positions: %v", err)
	}
}

// Only a Sales ad set outside a special ad category that names operating systems says it keeps to them.
func TestAdSetTargeting_HoldsUserOS(t *testing.T) {
	ios, women := []string{"iOS"}, []string{"female"}
	for name, tc := range map[string]struct {
		audience  AudienceTargeting
		objective string
		category  []string
		want      any
	}{
		"conversions":                   {audience: AudienceTargeting{UserOS: ios}, objective: " Conversions ", want: map[string]any{"individual_setting": map[string]any{"device": 0}}},
		"conversions, with an audience": {audience: AudienceTargeting{UserOS: ios, Genders: women}, objective: "conversions", want: map[string]any{"advantage_audience": 0, "individual_setting": map[string]any{"device": 0}}},
		"conversions, no system":        {audience: AudienceTargeting{Genders: women}, objective: "conversions", want: map[string]any{"advantage_audience": 0}},
		"traffic":                       {audience: AudienceTargeting{UserOS: ios}},
		"a special ad category":         {audience: AudienceTargeting{UserOS: ios}, objective: "conversions", category: []string{"EMPLOYMENT"}},
	} {
		got := adSetTargeting([]string{"US"}, &tc.audience, nil, nil, holdsUserOS(tc.objective, tc.category))["targeting_automation"]
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: targeting_automation = %v, want %v", name, got, tc.want)
		}
	}
}
