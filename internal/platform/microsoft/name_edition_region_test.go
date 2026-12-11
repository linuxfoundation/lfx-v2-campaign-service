// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package microsoft

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

// TestComposeName_EditionAndRegion pins #731: the edition year joins the Event segment when the
// event name has none, and the region of the first listed country is appended as the LAST segment,
// so no earlier segment moves.
func TestComposeName_EditionAndRegion(t *testing.T) {
	const head = "LFX | Search Campaign | cncf | "
	for _, tc := range []struct {
		name           string
		event, year    string
		stage, slot    string
		geo            []string
		want           string
		wantPreEdition string
	}{
		{name: "Madrid: the year and EMEA", event: "KubeCon Europe", year: "2027", geo: []string{"ES"},
			want: head + "KubeCon Europe 2027 | brief-1 | EMEA", wantPreEdition: head + "KubeCon Europe | brief-1"},
		{name: "an event name with a year keeps it", event: "KubeCon Europe 2027", year: "2027", geo: []string{"ES"},
			want: head + "KubeCon Europe 2027 | brief-1 | EMEA", wantPreEdition: head + "KubeCon Europe 2027 | brief-1"},
		{name: "no year known, no countries: Global", event: "KubeCon Europe",
			want: head + "KubeCon Europe | brief-1 | Global", wantPreEdition: head + "KubeCon Europe | brief-1"},
		{name: "the first listed country decides", event: "KubeCon", year: "2027", geo: []string{"AQ", "US", "ES"},
			want: head + "KubeCon 2027 | brief-1 | NA", wantPreEdition: head + "KubeCon | brief-1"},
		{name: "stage and slot stay where they were", event: "KubeCon", year: "2027", stage: "ToFU", slot: "brief-1-2", geo: []string{"IN"},
			want: head + "KubeCon 2027 | ToFU | brief-1-2 | India", wantPreEdition: head + "KubeCon | ToFU | brief-1-2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slot := tc.slot
			if slot == "" {
				slot = "brief-1"
			}
			in := CampaignInput{EventName: tc.event, Project: "cncf", NameSuffix: slot, StageToken: tc.stage, EditionYear: tc.year, GeoTargets: tc.geo}
			if got := composeName(in); got != tc.want {
				t.Errorf("composeName = %q, want %q", got, tc.want)
			}
			if got := preEditionName(in); got != tc.wantPreEdition {
				t.Errorf("preEditionName = %q, want %q", got, tc.wantPreEdition)
			}
		})
	}
}

// A name only the year and region push past Microsoft's 128-character limit keeps its pre-#731
// shape, which fit, so a create that went through before is not now refused; one over the limit
// either way stays the current name, which the create refuses.
func TestComposeName_OverTheLimitKeepsTheEarlierShape(t *testing.T) {
	in := CampaignInput{Project: "cncf", NameSuffix: "brief-1", EditionYear: "2027", GeoTargets: []string{"ES"}}
	overhead := utf8.RuneCountInString(preEditionName(CampaignInput{Project: "cncf", NameSuffix: "brief-1", EventName: "E"})) - 1

	in.EventName = strings.Repeat("E", maxCampaignNameRunes-overhead) // the earlier name exactly at the limit
	if got, want := composeName(in), preEditionName(in); got != want || utf8.RuneCountInString(got) != maxCampaignNameRunes {
		t.Errorf("at the limit before #731: composeName = %q (%d), want the earlier name %q", got, utf8.RuneCountInString(got), want)
	}
	in.EventName += "E" // now the earlier name is over too
	if got := composeName(in); !strings.HasSuffix(got, " 2027 | brief-1 | EMEA") {
		t.Errorf("over the limit either way: composeName = %q, want the current name", got)
	}
}

// TestCreateCampaign_EarlierNameReused runs the create path (#731): the campaign is found by its
// current name or, failing that, by the name it was given before #731, in ONE QueryByAccountId
// read; a found campaign is reused under the name it has, and only when neither exists is a
// campaign created, under the current name.
func TestCreateCampaign_EarlierNameReused(t *testing.T) {
	base := validInput()
	base.EditionYear = "2027"
	current, earlier := composeName(base), preEditionName(base)
	if current != "LFX | Search Campaign | CNCF | KubeCon 2027 | brief-1 | Global" || earlier != "LFX | Search Campaign | CNCF | KubeCon | brief-1" {
		t.Fatalf("fixture names: current %q, earlier %q", current, earlier)
	}
	// boundaryEvent makes the Global name 130 characters and the NA name 125.
	boundaryEvent := strings.Repeat("E", 76)
	boundaryIn := base
	boundaryIn.EventName = boundaryEvent
	boundaryNA := composeNameWith(boundaryIn, "2027", "NA")
	if n, g := utf8.RuneCountInString(boundaryNA), utf8.RuneCountInString(composeNameWith(boundaryIn, "2027", "Global")); n > maxCampaignNameRunes || g <= maxCampaignNameRunes {
		t.Fatalf("boundary fixture: NA %d, Global %d characters", n, g)
	}
	list := func(names ...string) string {
		var rows []string
		for i, n := range names {
			rows = append(rows, `{"Id":`+strconv.Itoa(500+i)+`,"Name":`+strconv.Quote(n)+`}`)
		}
		return `{"Campaigns":[` + strings.Join(rows, ",") + `]}`
	}
	for _, tc := range []struct {
		name               string
		upstream           []string
		wantPosted         bool
		wantID, wantName   string
		wantEarlierStepMsg bool
		// event replaces base's event name when set (the length-boundary row).
		event string
	}{
		{name: "neither exists: created under the current name", wantPosted: true, wantID: "321", wantName: current},
		{name: "created under the current name before: reused", upstream: []string{current}, wantID: "500", wantName: current},
		{name: "created before #731: reused under its earlier name", upstream: []string{earlier}, wantID: "500", wantName: earlier, wantEarlierStepMsg: true},
		{name: "the earlier name differs only in case: reused", upstream: []string{strings.ToUpper(earlier)}, wantID: "500", wantName: earlier, wantEarlierStepMsg: true},
		{name: "both exist: the current one wins", upstream: []string{earlier, current}, wantID: "501", wantName: current},
		{name: "an unrelated campaign is not reused", upstream: []string{"LFX | Search Campaign | CNCF | KubeCon | brief-2"}, wantPosted: true, wantID: "321", wantName: current},
		// The region comes from the request: a retry whose first country moved to another region
		// still finds the campaign an earlier attempt created (the geo reconcile then holds it to
		// the requested countries).
		{name: "created under another region: reused under it", upstream: []string{"LFX | Search Campaign | CNCF | KubeCon 2027 | brief-1 | EMEA"},
			wantID: "500", wantName: "LFX | Search Campaign | CNCF | KubeCon 2027 | brief-1 | EMEA", wantEarlierStepMsg: true},
		{name: "another region and the pre-#731 name exist: the other region wins", upstream: []string{earlier, "LFX | Search Campaign | CNCF | KubeCon 2027 | brief-1 | APAC"},
			wantID: "501", wantName: "LFX | Search Campaign | CNCF | KubeCon 2027 | brief-1 | APAC", wantEarlierStepMsg: true},
		// At the 128-character boundary: with no country the Global name is over the limit and the
		// retry falls back to the pre-#731 shape, while an earlier attempt's NA name fit. It is
		// still found.
		{name: "the current name fell back for length, an earlier attempt's NA name fit: reused", event: boundaryEvent,
			upstream: []string{boundaryNA}, wantID: "500", wantName: boundaryNA, wantEarlierStepMsg: true},
		{name: "another brief's campaign in another region is not reused", upstream: []string{"LFX | Search Campaign | CNCF | KubeCon 2027 | brief-2 | EMEA"},
			wantPosted: true, wantID: "321", wantName: current},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The handler runs on the server's goroutine, so it hands what it saw over under mu.
			var (
				mu      sync.Mutex
				lookups int
				posted  []string
			)
			inner := (&campaignsAPI{getBody: list(tc.upstream...)}).handler(t)
			c := newAPIClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/Campaigns/QueryByAccountId"):
					mu.Lock()
					lookups++
					mu.Unlock()
				case strings.HasSuffix(r.URL.Path, "/Campaigns"):
					var req createCampaignsRequest
					body, _ := io.ReadAll(r.Body)
					_ = json.Unmarshal(body, &req)
					r.Body = io.NopCloser(bytes.NewReader(body))
					mu.Lock()
					for _, cmp := range req.Campaigns {
						posted = append(posted, cmp.Name)
					}
					mu.Unlock()
				}
				inner(w, r)
			})
			in := base
			if tc.event != "" {
				in.EventName = tc.event
			}
			res, err := c.CreateCampaign(context.Background(), in)
			mu.Lock()
			gotLookups, gotPosted := lookups, append([]string(nil), posted...)
			mu.Unlock()
			if err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			if gotLookups != 1 {
				t.Errorf("campaign lookups = %d, want 1 (every name checked in one read)", gotLookups)
			}
			if got := len(gotPosted) == 1; got != tc.wantPosted {
				t.Fatalf("campaign POSTed = %q, want a POST %v", gotPosted, tc.wantPosted)
			}
			if tc.wantPosted && gotPosted[0] != composeName(in) {
				t.Errorf("POSTed name %q, want %q", gotPosted[0], composeName(in))
			}
			if res.CampaignID != tc.wantID || res.CampaignName != tc.wantName {
				t.Errorf("campaign = %q %q, want %q %q", res.CampaignID, res.CampaignName, tc.wantID, tc.wantName)
			}
			sawEarlier := strings.Contains(strings.Join(res.Steps, "\n"), "under its earlier name")
			if sawEarlier != tc.wantEarlierStepMsg {
				t.Errorf("earlier-name step present = %v, want %v: %q", sawEarlier, tc.wantEarlierStepMsg, res.Steps)
			}
		})
	}
}

// A matched earlier name with no usable id is UNCONFIRMED, never "absent": a create there could
// duplicate the campaign an attempt before #731 made.
func TestCreateCampaign_EarlierNameWithNoIDIsUnconfirmed(t *testing.T) {
	base := validInput()
	base.EditionYear = "2027"
	var posted createCampaignsRequest
	api := &campaignsAPI{getBody: `{"Campaigns":[{"Id":null,"Name":` + strconv.Quote(preEditionName(base)) + `}]}`, postSeen: &posted}
	c := newAPIClient(t, api.handler(t))
	res, err := c.CreateCampaign(context.Background(), base)
	if err == nil || !strings.Contains(err.Error(), "no usable id") {
		t.Fatalf("CreateCampaign err = %v, want the no-usable-id UNCONFIRMED error", err)
	}
	if res == nil || res.CampaignName != composeName(base) {
		t.Errorf("result = %+v, want a name partial for the current name", res)
	}
	if len(posted.Campaigns) != 0 {
		t.Errorf("a campaign was POSTed: %+v", posted.Campaigns)
	}
}

// campaignLookupNames: the current name first, every other region's shape in a fixed order, then the
// pre-#731 name, with no name listed twice; an over-long name that fell back to the pre-#731 shape
// checks only itself.
func TestCampaignLookupNames(t *testing.T) {
	in := CampaignInput{EventName: "KubeCon", Project: "cncf", NameSuffix: "brief-1", EditionYear: "2027", GeoTargets: []string{"ES"}}
	const head = "LFX | Search Campaign | cncf | KubeCon 2027 | brief-1 | "
	want := []string{head + "EMEA", head + "NA", head + "APAC", head + "India", head + "LATAM", head + "Global", "LFX | Search Campaign | cncf | KubeCon | brief-1"}
	if got := campaignLookupNames(in, composeName(in)); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("campaignLookupNames = %q\nwant %q", got, want)
	}
	// At the boundary: the EMEA name is over 128 characters, so the current name falls back to the
	// pre-#731 shape, but the NA name fits and an earlier attempt may hold it; the longer region
	// names are left out, since no campaign can carry them.
	in.EventName = strings.Repeat("E", 77)
	na := composeNameWith(in, in.EditionYear, "NA")
	if got, want := campaignLookupNames(in, composeName(in)), []string{preEditionName(in), na}; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("at the boundary: campaignLookupNames = %q\nwant %q", got, want)
	}
}
