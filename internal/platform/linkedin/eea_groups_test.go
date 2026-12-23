// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// eeaRefusalBody is LinkedIn's answer to groups beside an EEA geo, as the 30 Nov 2026 probe on
// 509430019 recorded it (#696).
const eeaRefusalBody = `{"status":400,"code":"TARGETING_EEA_GEO_FOR_FACET_NOT_ALLOWED","message":"Facet urn:li:adTargetingFacet:groups cannot be used when inclusively targeting European Economic Area geos: [101282230]."}`

// TestUpstreamErrorCode pins what may be repeated from LinkedIn's error envelope: the code of a
// definite 4xx, only when enum-shaped and from a body identityjson accepts, never the message.
func TestUpstreamErrorCode(t *testing.T) {
	apiErr := func(status int, body string) error {
		return &apiError{StatusCode: status, Method: http.MethodPost, Path: "adCampaigns", raw: []byte(body)}
	}
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"eea refusal", apiErr(400, eeaRefusalBody), eeaGroupsRefusedCode},
		{"no status field", apiErr(403, `{"code":"UGC_FORBIDDEN"}`), "UGC_FORBIDDEN"},
		{"wrapped", errors.Join(errors.New("ctx"), apiErr(400, eeaRefusalBody)), eeaGroupsRefusedCode},
		{"status disagrees with response", apiErr(400, `{"status":403,"code":"UGC_FORBIDDEN"}`), ""},
		{"not enum-shaped", apiErr(400, `{"status":400,"code":"see https://x.test/?t=abc"}`), ""},
		{"lower case", apiErr(400, `{"status":400,"code":"bad_request"}`), ""},
		{"duplicated key", apiErr(400, `{"status":400,"code":"A_CODE","code":"B_CODE"}`), ""},
		{"no code", apiErr(400, `{"status":400,"message":"bad"}`), ""},
		{"5xx", apiErr(500, `{"status":500,"code":"INTERNAL_ERROR"}`), ""},
		{"not json", apiErr(400, `<html>`), ""},
		{"not an api error", errors.New("TARGETING_EEA_GEO_FOR_FACET_NOT_ALLOWED"), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := UpstreamErrorCode(tc.err); got != tc.want {
				t.Errorf("UpstreamErrorCode = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestBuildProfileTargeting_OmitGroupsKeepsSkills pins the resend's targeting: the profile's
// skills, job functions and exclusions, and no groups key at all.
func TestBuildProfileTargeting_OmitGroupsKeepsSkills(t *testing.T) {
	c := NewClient(Credentials{AccessToken: "t"}, testConfig())
	full, err := c.buildProfileTargeting("cloud-native", []string{"urn:li:geo:101282230"}, nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	omitted, err := c.buildProfileTargeting("cloud-native", []string{"urn:li:geo:101282230"}, nil, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if !sendsGroups(full) || sendsGroups(omitted) {
		t.Fatalf("sendsGroups(full)=%v sendsGroups(omitted)=%v, want true and false", sendsGroups(full), sendsGroups(omitted))
	}
	b, _ := json.Marshal(omitted)
	if strings.Contains(string(b), "adTargetingFacet:groups") {
		t.Errorf("omitted targeting still names the groups facet: %s", b)
	}
	for _, want := range []string{"urn:li:skill:1", "urn:li:geo:101282230", "urn:li:function:8", "urn:li:seniority:1"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("omitted targeting lost %s: %s", want, b)
		}
	}
}

// eeaCampaignServer answers the campaign lookup with nothing and each campaign POST from
// answers in turn, recording every POST body.
func eeaCampaignServer(t *testing.T, answers ...func(w http.ResponseWriter)) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var posts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"elements":[],"metadata":{"nextPageToken":""}}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		n := len(posts)
		posts = append(posts, string(b))
		mu.Unlock()
		if n >= len(answers) {
			t.Errorf("campaign POST %d was not expected", n+1)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		answers[n](w)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), posts...)
	}
}

func answerStatus(status int, body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func answerCreated(id string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("x-restli-id", "urn:li:sponsoredCampaign:"+id)
		_, _ = io.WriteString(w, `{}`)
	}
}

// TestCreateSponsoredCampaign_EEAGroupsRefusal covers the #696 resend: a profile create refused
// for groups beside an EEA geo is sent once more without groups; custom targeting and any other
// refusal are not resent.
//
// The no-groups and groups-only rows pin the two guards on the resend: a body that sent no groups
// cannot change by dropping them, and a groups-only profile would go out with no interest facet.
func TestCreateSponsoredCampaign_EEAGroupsRefusal(t *testing.T) {
	customGroups := &Targeting{Include: []map[string][]string{{"groups": {"urn:li:group:5"}}}}
	cfg := testConfig()
	cfg.TargetingProfiles = append(cfg.TargetingProfiles,
		TargetingProfileConfig{ID: "skills-only", Skills: []string{"urn:li:skill:1"}},
		TargetingProfileConfig{ID: "groups-only", Groups: []string{"urn:li:group:100"}},
	)
	refused := []func(http.ResponseWriter){answerStatus(400, eeaRefusalBody)}
	cases := []struct {
		name        string
		profile     string
		custom      *Targeting
		answers     []func(w http.ResponseWriter)
		wantID      string
		wantOmitted bool
		wantPosts   int
		facet       string
	}{
		{"profile resent without groups", "cloud-native", nil, []func(http.ResponseWriter){answerStatus(400, eeaRefusalBody), answerCreated("200")}, "200", true, 2, ""},
		{"resend refused too", "cloud-native", nil, []func(http.ResponseWriter){answerStatus(400, eeaRefusalBody), answerStatus(400, `{"status":400,"code":"FIELD_VALUE_TOO_LOW"}`)}, "", true, 2, ""},
		{"custom targeting not resent", "cloud-native", customGroups, refused, "", false, 1, ""},
		{"other refusal not resent", "cloud-native", nil, []func(http.ResponseWriter){answerStatus(400, `{"status":400,"code":"FIELD_VALUE_TOO_LOW"}`)}, "", false, 1, ""},
		{"profile without groups not resent", "skills-only", nil, refused, "", false, 1, ""},
		{"groups-only profile not resent", "groups-only", nil, refused, "", false, 1, ""},
		// #837: the resend keeps a permanent-only choice; the body comparison below proves only the
		// groups changed.
		{"permanent-only profile resent without groups", "cloud-native", nil, []func(http.ResponseWriter){answerStatus(400, eeaRefusalBody), answerCreated("200")}, "200", true, 2, FacetProfileLocations},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, posts := eeaCampaignServer(t, tc.answers...)
			c := NewClient(Credentials{AccessToken: "t"}, cfg, WithBaseURL(srv.URL), WithClock(fixedClock()))
			_, endMs := testScheduleMs(t, c)
			id, _, omitted, err := c.createSponsoredCampaign(
				context.Background(),
				"123456789", "100", "Name", "2099-01-01", endMs,
				100, []string{"urn:li:geo:101282230"}, tc.facet, tc.profile, nil, tc.custom,
				false, campaignBiddingPlan{}, "", campaignTypeSponsoredUpdates, "", DeliveryOptions{}, "",
			)
			if id != tc.wantID || omitted != tc.wantOmitted || (err == nil) != (tc.wantID != "") {
				t.Fatalf("id=%q omitted=%v err=%v, want id=%q omitted=%v", id, omitted, err, tc.wantID, tc.wantOmitted)
			}
			got := posts()
			if len(got) != tc.wantPosts {
				t.Fatalf("campaign POSTs = %d, want %d", len(got), tc.wantPosts)
			}
			wantFacet := "urn:li:adTargetingFacet:locations"
			if tc.facet == FacetProfileLocations {
				wantFacet = "urn:li:adTargetingFacet:profileLocations"
			}
			if !strings.Contains(got[0], `"`+wantFacet+`":["urn:li:geo:101282230"]`) ||
				strings.Count(got[0], "adTargetingFacet:locations")+strings.Count(got[0], "adTargetingFacet:profileLocations") != 1 {
				t.Errorf("first POST must send the geo under %s only: %s", wantFacet, got[0])
			}
			if sentGroups := strings.Contains(got[0], `"urn:li:adTargetingFacet:groups":["`); sentGroups != (tc.profile != "skills-only") {
				t.Errorf("first POST groups = %v for profile %s: %s", sentGroups, tc.profile, got[0])
			}
			if tc.wantPosts == 2 {
				if strings.Contains(got[1], "adTargetingFacet:groups") || !strings.Contains(got[1], "urn:li:skill:1") {
					t.Errorf("resend must drop groups and keep skills: %s", got[1])
				}
				if strings.Replace(got[0], `"urn:li:adTargetingFacet:groups":["urn:li:group:100"],`, "", 1) != got[1] {
					t.Errorf("resend differs from the first POST by more than groups:\nfirst:  %s\nresend: %s", got[0], got[1])
				}
			}
		})
	}
}
