// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package twitter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// TestBuildTwitterCampaignName_Region pins #728: the Region segment is the region of the first
// GeoTargets country the shared table (nameregion) lists, as on Meta and Reddit; Global when no
// country is targeted or none is listed.
func TestBuildTwitterCampaignName_Region(t *testing.T) {
	for _, tc := range []struct {
		name string
		geo  []string
		want string
	}{
		{"no countries", nil, "Global"},
		{"Spain", []string{"ES"}, "EMEA"},
		{"the first country decides", []string{"US", "ES"}, "NA"},
		{"an unlisted first country is passed over", []string{"AQ", "ES"}, "EMEA"},
		{"only unlisted countries", []string{"AQ"}, "Global"},
		{"case and space are ignored", []string{" es "}, "EMEA"},
		{"Brazil", []string{"BR"}, "LATAM"},
		{"India keeps its own region", []string{"IN"}, "India"},
		{"Japan", []string{"JP"}, "APAC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := CampaignInput{EventName: "KubeCon", Project: "cncf", GeoTargets: tc.geo}
			want := "Events | KubeCon | " + tc.want + " | Traffic | Prospecting | Promoted Post | cncf | MoFU"
			if got := buildTwitterCampaignName(in); got != want {
				t.Errorf("name = %q, want %q", got, want)
			}
		})
	}
}

// TestCreateCampaign_RegionNameAndEarlierNames runs the create path: a Spain campaign is created
// under its EMEA name (with the edition year and the goal's objective since #731), and a retry
// spanning #731, #728 or #587, or one changing the conversion goal, reuses the campaign an earlier
// attempt created under the name it
// composed then, rather than creating a second one.
func TestCreateCampaign_RegionNameAndEarlierNames(t *testing.T) {
	// tail is the pre-#731 shape (Awareness, no year); current the one composed now.
	const tail = " | Awareness | Prospecting | Promoted Post | CNCF | MoFU"
	const current = " | Traffic | Prospecting | Promoted Post | CNCF | MoFU"
	const conversions = " | Conversions | Prospecting | Promoted Post | CNCF | MoFU"
	const (
		retargetingGlobal = "Events | KubeCon | Global | Awareness | Retargeting #2 | Promoted Post | CNCF | MoFU"
		retargetingLegacy = "Events | KubeCon | Global | Awareness | Prospecting retargeting #2 | Promoted Post | CNCF | MoFU"
	)
	for _, tc := range []struct {
		name             string
		geo              []string
		tactic, slot     string
		year, goal       string
		upstream         []string // the campaign names X already holds, listed as cmp7, cmp8, ...
		wantPosted       string   // the campaign POST's name ("" = no POST, reused)
		wantName, wantID string
		wantLookups      int // campaign name lookups (GET campaigns)
	}{
		{name: "Spain, new: created as EMEA", geo: []string{"ES"},
			wantPosted: "Events | KubeCon | EMEA" + current, wantName: "Events | KubeCon | EMEA" + current, wantID: "cmp1", wantLookups: 4},
		{name: "no countries, new: created as Global, one fallback lookup",
			wantPosted: "Events | KubeCon | Global" + current, wantName: "Events | KubeCon | Global" + current, wantID: "cmp1", wantLookups: 3},
		{name: "Spain, created under the current name before: reused", geo: []string{"ES"}, upstream: []string{"Events | KubeCon | EMEA" + current},
			wantName: "Events | KubeCon | EMEA" + current, wantID: "cmp7", wantLookups: 1},
		{name: "Spain, created as EMEA Awareness before #731: reused", geo: []string{"ES"}, upstream: []string{"Events | KubeCon | EMEA" + tail},
			wantName: "Events | KubeCon | EMEA" + tail, wantID: "cmp7", wantLookups: 3},
		{name: "Spain, created as Global before #728: reused", geo: []string{"ES"}, upstream: []string{"Events | KubeCon | Global" + tail},
			wantName: "Events | KubeCon | Global" + tail, wantID: "cmp7", wantLookups: 4},
		// A labelled name tells the two oldest fallbacks apart: an unlabelled one composes the same
		// name under both.
		{name: "Spain retargeting, created as Global before #728: reused", geo: []string{"ES"}, tactic: "retargeting", slot: "#2",
			upstream: []string{retargetingGlobal}, wantName: retargetingGlobal, wantID: "cmp7", wantLookups: 4},
		{name: "Spain retargeting, created before #587: reused", geo: []string{"ES"}, tactic: "retargeting", slot: "#2",
			upstream: []string{retargetingLegacy}, wantName: retargetingLegacy, wantID: "cmp7", wantLookups: 5},
		{name: "both earlier names exist: the newer is reused and the walk stops", geo: []string{"ES"}, tactic: "retargeting", slot: "#2",
			upstream: []string{retargetingLegacy, retargetingGlobal}, wantName: retargetingGlobal, wantID: "cmp8", wantLookups: 4},
		// #731: a Madrid edition whose event name carries no year.
		{name: "Madrid 2027, new: the year and Traffic", geo: []string{"ES"}, year: "2027",
			wantPosted: "Events | KubeCon 2027 | EMEA" + current, wantName: "Events | KubeCon 2027 | EMEA" + current, wantID: "cmp1", wantLookups: 4},
		{name: "Madrid 2027 conversions, new: the year and Conversions", geo: []string{"ES"}, year: "2027", goal: GoalWebsiteConversions,
			wantPosted: "Events | KubeCon 2027 | EMEA" + conversions, wantName: "Events | KubeCon 2027 | EMEA" + conversions, wantID: "cmp1", wantLookups: 4},
		{name: "Madrid 2027 conversions, created before #731: reused", geo: []string{"ES"}, year: "2027", goal: GoalWebsiteConversions,
			upstream: []string{"Events | KubeCon | EMEA" + tail}, wantName: "Events | KubeCon | EMEA" + tail, wantID: "cmp7", wantLookups: 3},
		{name: "Madrid 2027, created as Conversions, retried without the goal: reused", geo: []string{"ES"}, year: "2027",
			upstream: []string{"Events | KubeCon 2027 | EMEA" + conversions}, wantName: "Events | KubeCon 2027 | EMEA" + conversions, wantID: "cmp7", wantLookups: 2},
		{name: "Madrid 2027, created as Traffic, retried with the conversion goal: reused", geo: []string{"ES"}, year: "2027", goal: GoalWebsiteConversions,
			upstream: []string{"Events | KubeCon 2027 | EMEA" + current}, wantName: "Events | KubeCon 2027 | EMEA" + current, wantID: "cmp7", wantLookups: 2},
		{name: "Madrid 2027, the pre-#731 and the current name both exist: the current is reused", geo: []string{"ES"}, year: "2027",
			upstream: []string{"Events | KubeCon | EMEA" + tail, "Events | KubeCon 2027 | EMEA" + current},
			wantName: "Events | KubeCon 2027 | EMEA" + current, wantID: "cmp8", wantLookups: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var posted []string
			lookups := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				p := r.URL.Path
				switch {
				case r.Method == http.MethodGet && p == "/12/targeting_criteria/locations":
					code := r.URL.Query().Get("country_code")
					_, _ = w.Write([]byte(countryBody(code, "loc"+code)))
				case r.Method == http.MethodGet && strings.HasSuffix(p, "/accounts/acc1"):
					_, _ = w.Write([]byte(`{"data":{"name":"LF Events"}}`))
				case r.Method == http.MethodGet && strings.HasSuffix(p, "/campaigns"):
					// X's search narrows by q; the client compares the name exactly, so listing every
					// campaign on every lookup is enough.
					mu.Lock()
					lookups++
					mu.Unlock()
					data := []map[string]string{}
					for i, n := range tc.upstream {
						data = append(data, map[string]string{"id": "cmp" + strconv.Itoa(7+i), "name": n})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
				case r.Method == http.MethodGet:
					_, _ = w.Write([]byte(`{"data":[]}`))
				case strings.HasSuffix(p, "/targeting_criteria"):
					q := r.URL.Query()
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "tc1", "line_item_id": q.Get("line_item_id"),
						"targeting_type": q.Get("targeting_type"), "targeting_value": q.Get("targeting_value"), "deleted": false}})
				case strings.HasSuffix(p, "/campaigns"):
					mu.Lock()
					posted = append(posted, r.URL.Query().Get("name"))
					mu.Unlock()
					_, _ = w.Write([]byte(`{"data":{"id":"cmp1"}}`))
				case strings.HasSuffix(p, "/line_items"):
					_, _ = w.Write([]byte(`{"data":{"id":"li1"}}`))
				case strings.HasSuffix(p, "/promoted_tweets"):
					_, _ = w.Write([]byte(`{"data":[{"id":"pt1"}]}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			c := NewClient(
				Credentials{ConsumerKey: "ck", ConsumerSecret: "cs", AccessToken: "at", AccessTokenSecret: "ats"},
				AccountConfig{AccountID: "acc1", FundingInstrumentID: "fi1"},
				WithBaseURL(srv.URL), WithWriteDelay(0),
			)
			c.nonceFn = func() string { return "n" }
			c.timeFn = staticTime

			in := targetingInput(tc.geo, nil)
			in.Tactic, in.SlotToken, in.EditionYear = tc.tactic, tc.slot, tc.year
			if tc.goal != "" {
				in.Goal, in.PrimaryWebEventTag = tc.goal, "o3bk1"
			}
			res, err := c.CreateCampaign(context.Background(), in)
			if err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			mu.Lock()
			got := append([]string(nil), posted...)
			gotLookups := lookups
			mu.Unlock()
			if gotLookups != tc.wantLookups {
				t.Errorf("campaign name lookups = %d, want %d", gotLookups, tc.wantLookups)
			}
			var want []string
			if tc.wantPosted != "" {
				want = []string{tc.wantPosted}
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("campaign POST names = %q, want %q", got, want)
			}
			if res.CampaignID != tc.wantID || res.CampaignName != tc.wantName {
				t.Errorf("campaign = %q %q, want %q %q", res.CampaignID, res.CampaignName, tc.wantID, tc.wantName)
			}
		})
	}
}

// TestBuildTwitterCampaignName_OverTheLimit pins #731's length rule: a name only the edition year
// and objective push past X's 255-rune limit keeps its pre-#731 shape, which fit, so a create that
// went through before is not refused now; under the limit the new shape is kept, and a name over the
// limit in both shapes stays the new one, which the create refuses.
func TestBuildTwitterCampaignName_OverTheLimit(t *testing.T) {
	newIn := func(event string) CampaignInput {
		return CampaignInput{EventName: event, Project: "cncf", EditionYear: "2027", Goal: GoalWebsiteConversions}
	}
	overhead := len([]rune(preEditionTwitterCampaignName(newIn(""))))
	atTheBound := strings.Repeat("E", maxEntityNameLen-overhead) // the pre-#731 name exactly at the limit
	for _, tc := range []struct {
		name, event string
		wantEarlier bool
	}{
		{"under the limit: the new shape", "KubeCon", false},
		{"only the year and objective overflow: the pre-#731 shape", atTheBound, true},
		{"both shapes overflow: the new shape, refused", atTheBound + "E", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := newIn(tc.event)
			got := buildTwitterCampaignName(in)
			if earlier := preEditionTwitterCampaignName(in); (got == earlier) != tc.wantEarlier {
				t.Errorf("name = %q, pre-#731 shape = %v, want %v", got, got == earlier, tc.wantEarlier)
			}
			if !tc.wantEarlier && !strings.Contains(got, " 2027 | Global | Conversions | ") {
				t.Errorf("name = %q, want the year and Conversions", got)
			}
			if fits := validateEntityName("campaign", got) == nil; fits != (tc.name != "both shapes overflow: the new shape, refused") {
				t.Errorf("name of %d runes fits = %v", len([]rune(got)), fits)
			}
		})
	}
}
