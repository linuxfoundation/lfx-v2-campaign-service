// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// v27Client is biddingClient on Graph v27.0.
func v27Client(srvURL string) *Client {
	return NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777", PageID: "987654321", CurrencyOffset: 100},
		WithGraphV27(), WithBaseURL(srvURL), WithClock(fixedMetaClock()))
}

// On v27.0 each kind of creative opts out of catalog products, with or without an enrollment of its own,
// which is otherwise unchanged; on v25.0 none names product_extensions.
func TestCreateCampaign_CatalogProductsOptedOut(t *testing.T) {
	const optOut = `{"enroll_status":"OPT_OUT","action_metadata":{"type":"MANUAL"}}`
	for name, input := range map[string]func() CampaignInput{"variant": metaFieldInput, "carousel": carouselInput, "dynamic": dynamicInput} {
		for _, enrollment := range []string{"", EnrollOptIn} {
			if name == "dynamic" && enrollment != "" {
				continue // refused together
			}
			t.Run(name+" "+enrollment, func(t *testing.T) {
				features := func(client func(string) *Client) map[string]json.RawMessage {
					srv := newAdSetsServer(t, nil)
					in := input()
					in.CreativeEnrollment = enrollment
					if _, err := client(srv.URL).CreateCampaign(context.Background(), in); err != nil {
						t.Fatal(err)
					}
					sent := srv.bodies("adcreatives")
					if len(sent) != 1 {
						t.Fatalf("%d creatives, want 1", len(sent))
					}
					raw, err := json.Marshal(sent[0]["degrees_of_freedom_spec"])
					if err != nil {
						t.Fatal(err)
					}
					var spec struct {
						Features map[string]json.RawMessage `json:"creative_features_spec"`
					}
					if err := json.Unmarshal(raw, &spec); err != nil {
						t.Fatal(err)
					}
					return spec.Features
				}
				before, after := features(func(u string) *Client { return biddingClient(u, 100) }), features(v27Client)
				if _, has := before["product_extensions"]; has || (len(before) > 0) != (enrollment != "") {
					t.Errorf("v25.0 features = %s", before)
				}
				if !sameJSON(t, after["product_extensions"], optOut) {
					t.Errorf("v27.0 product_extensions = %s, want %s", after["product_extensions"], optOut)
				}
				delete(after, "product_extensions")
				if len(after) != len(before) {
					t.Errorf("v27.0 features = %s, want v25.0's %s", after, before)
				}
				for f, v := range before {
					if !sameJSON(t, after[f], string(v)) {
						t.Errorf("%s = %s, want %s", f, after[f], v)
					}
				}
			})
		}
	}
}

// Both ways of creating ad sets send device 0 for a Sales ad set that names an operating system, and
// not in a special ad category.
func TestCreateCampaign_HoldsUserOS(t *testing.T) {
	for name, category := range map[string][]string{"no category": nil, "a special ad category": {"EMPLOYMENT"}} {
		for _, n := range []int{0, 2} {
			t.Run(fmt.Sprintf("%s, %d ad sets", name, n), func(t *testing.T) {
				srv := newAdSetsServer(t, nil)
				in := adSetsInput(n)
				in.Objective, in.PixelID, in.SpecialAdCategories = "conversions", "4242", category
				if category != nil {
					in.SpecialAdCategoryCountries = []string{"US"}
				}
				ios := &AudienceTargeting{UserOS: []string{"iOS"}}
				if n == 0 {
					in.Budget, in.GeoTargets, in.Targeting = 10, []string{"US"}, ios
				}
				for i := range in.AdSets {
					in.AdSets[i].Targeting, in.AdSets[i].GeoTargets = ios, []string{"US"}
				}
				if _, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in); err != nil {
					t.Fatal(err)
				}
				sent := srv.bodies("adsets")
				if len(sent) != max(n, 1) {
					t.Fatalf("%d ad sets, want %d", len(sent), max(n, 1))
				}
				for i, body := range sent {
					targeting := body["targeting"].(map[string]any)
					if !reflect.DeepEqual(targeting["user_os"], []any{"iOS"}) {
						t.Errorf("ad set %d user_os = %v", i+1, targeting["user_os"])
					}
					automation, _ := targeting["targeting_automation"].(map[string]any)
					setting, held := automation["individual_setting"]
					if held != (category == nil) || held && !reflect.DeepEqual(setting, map[string]any{"device": float64(0)}) {
						t.Errorf("ad set %d targeting_automation = %v", i+1, automation)
					}
				}
			})
		}
	}
}
