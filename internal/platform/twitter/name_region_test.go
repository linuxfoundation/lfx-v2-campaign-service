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
			want := "Events | KubeCon | " + tc.want + " | Awareness | Prospecting | Promoted Post | cncf | MoFU"
			if got := buildTwitterCampaignName(in); got != want {
				t.Errorf("name = %q, want %q", got, want)
			}
		})
	}
}

// TestCreateCampaign_RegionNameAndEarlierNames runs the create path: a Spain campaign is created
// under its EMEA name, and a retry spanning #728 (or #587) reuses the campaign an earlier attempt
// created under the name it composed then, rather than creating a second one.
func TestCreateCampaign_RegionNameAndEarlierNames(t *testing.T) {
	const tail = " | Awareness | Prospecting | Promoted Post | CNCF | MoFU"
	const (
		retargetingGlobal = "Events | KubeCon | Global | Awareness | Retargeting #2 | Promoted Post | CNCF | MoFU"
		retargetingLegacy = "Events | KubeCon | Global | Awareness | Prospecting retargeting #2 | Promoted Post | CNCF | MoFU"
	)
	for _, tc := range []struct {
		name             string
		geo              []string
		tactic, slot     string
		upstream         []string // the campaign names X already holds, listed as cmp7, cmp8, ...
		wantPosted       string   // the campaign POST's name ("" = no POST, reused)
		wantName, wantID string
		wantLookups      int // campaign name lookups (GET campaigns)
	}{
		{name: "Spain, new: created as EMEA", geo: []string{"ES"},
			wantPosted: "Events | KubeCon | EMEA" + tail, wantName: "Events | KubeCon | EMEA" + tail, wantID: "cmp1", wantLookups: 2},
		{name: "no countries, new: created as Global, no fallback lookup",
			wantPosted: "Events | KubeCon | Global" + tail, wantName: "Events | KubeCon | Global" + tail, wantID: "cmp1", wantLookups: 1},
		{name: "Spain, created as EMEA before: reused", geo: []string{"ES"}, upstream: []string{"Events | KubeCon | EMEA" + tail},
			wantName: "Events | KubeCon | EMEA" + tail, wantID: "cmp7", wantLookups: 1},
		{name: "Spain, created as Global before #728: reused", geo: []string{"ES"}, upstream: []string{"Events | KubeCon | Global" + tail},
			wantName: "Events | KubeCon | Global" + tail, wantID: "cmp7", wantLookups: 2},
		// A labelled name tells the two fallbacks apart: an unlabelled one composes the same name
		// under both.
		{name: "Spain retargeting, created as Global before #728: reused", geo: []string{"ES"}, tactic: "retargeting", slot: "#2",
			upstream: []string{retargetingGlobal}, wantName: retargetingGlobal, wantID: "cmp7", wantLookups: 2},
		{name: "Spain retargeting, created before #587: reused", geo: []string{"ES"}, tactic: "retargeting", slot: "#2",
			upstream: []string{retargetingLegacy}, wantName: retargetingLegacy, wantID: "cmp7", wantLookups: 3},
		{name: "both earlier names exist: the newer is reused and the walk stops", geo: []string{"ES"}, tactic: "retargeting", slot: "#2",
			upstream: []string{retargetingLegacy, retargetingGlobal}, wantName: retargetingGlobal, wantID: "cmp8", wantLookups: 2},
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
			in.Tactic, in.SlotToken = tc.tactic, tc.slot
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
