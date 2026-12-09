// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestEditionEventName(t *testing.T) {
	for _, tc := range []struct{ event, year, want string }{
		{"KubeCon Europe", "2027", "KubeCon Europe 2027"},
		{"KubeCon Europe", " 2028 ", "KubeCon Europe 2028"},
		{"KubeCon Europe 2027", "2027", "KubeCon Europe 2027"},
		// A name that already names a year keeps it, even another one: the name is the operator's.
		{"KubeCon Europe 2026", "2027", "KubeCon Europe 2026"},
		{"2027 Open Source Summit", "2027", "2027 Open Source Summit"},
		{"KubeCon Europe", "", "KubeCon Europe"},
		{"KubeCon Europe", "27", "KubeCon Europe"},
		{"KubeCon Europe", "2027 | x", "KubeCon Europe"},
		{"KubeCon Europe", "3027", "KubeCon Europe"},
		// Digits that are not a whole year do not count as one.
		{"KubeCon 12027", "2027", "KubeCon 12027 2027"},
	} {
		if got := editionEventName(tc.event, tc.year); got != tc.want {
			t.Errorf("editionEventName(%q, %q) = %q, want %q", tc.event, tc.year, got, tc.want)
		}
	}
}

func TestCampaignGroupName(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   CampaignInput
		want string
	}{
		{"no brief id or year: the earlier name", CampaignInput{}, "Events | KubeCon | tlf"},
		{"brief id and year", CampaignInput{BriefID: "3F2A9C1B-7D4E-4A11-9B2C-0E5F6A7B8C9D", EditionYear: "2027"}, "Events | KubeCon 2027 | tlf | 3f2a9c1b7d4e"},
		{"a short id is kept whole", CampaignInput{BriefID: "abc123"}, "Events | KubeCon | tlf | abc123"},
		{"a non-hex id never reaches the name", CampaignInput{BriefID: "brief | 1"}, "Events | KubeCon | tlf"},
	} {
		if got := campaignGroupName("KubeCon", "tlf", tc.in); got != tc.want {
			t.Errorf("%s: campaignGroupName = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// editionAccount fakes a LinkedIn ad account that keeps the campaign groups and campaigns created
// in it, so a later CreateCampaign finds them by name as LinkedIn would. failFirstCampaignPOST
// commits the first campaign create and then answers 500, LinkedIn's in-flight ambiguity.
type editionAccount struct {
	mu                    sync.Mutex
	groups                map[string]int // name -> id
	campaigns             map[string]int // name -> id, every campaign in group order of creation
	campaignGroup         map[int]int    // campaign id -> group id
	groupPOSTs            []string
	campaignPOSTs         []string
	failFirstCampaignPOST bool
	nextID                int
}

func newEditionAccount(t *testing.T) (*editionAccount, *httptest.Server) {
	t.Helper()
	a := &editionAccount{groups: map[string]int{}, campaigns: map[string]int{}, campaignGroup: map[int]int{}, nextID: 100}
	srv := httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(srv.Close)
	return a, srv
}

func (a *editionAccount) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := r.URL.Path
	if r.Method == http.MethodGet {
		var elements []map[string]any
		switch {
		case strings.Contains(path, "adCampaignGroups/"):
			// A group read (ensureCampaignGroupCoversEnd): no end, so it covers every campaign.
			id := path[strings.LastIndex(path, "/")+1:]
			_, _ = io.WriteString(w, `{"id":`+id+`,"runSchedule":{"start":1}}`)
			return
		case strings.Contains(path, "adCampaignGroups"):
			for name, id := range a.groups {
				elements = append(elements, map[string]any{"name": name, "status": "ACTIVE", "id": id})
			}
		case strings.Contains(path, "adCampaigns"):
			for name, id := range a.campaigns {
				elements = append(elements, map[string]any{
					"name": name, "status": "PAUSED", "id": id,
					"campaignGroup":          "urn:li:sponsoredCampaignGroup:" + strconv.Itoa(a.campaignGroup[id]),
					"optimizationTargetType": "MAX_CLICK",
				})
			}
		}
		if elements == nil {
			elements = []map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"elements": elements, "metadata": map[string]string{"nextPageToken": ""}})
		return
	}
	var body struct {
		Name          string `json:"name"`
		CampaignGroup string `json:"campaignGroup"`
	}
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	switch {
	case strings.Contains(path, "adCampaignGroups"):
		a.nextID++
		a.groups[body.Name] = a.nextID
		a.groupPOSTs = append(a.groupPOSTs, body.Name)
		w.Header().Set("x-restli-id", "urn:li:sponsoredCampaignGroup:"+strconv.Itoa(a.nextID))
		_, _ = io.WriteString(w, `{}`)
	case strings.Contains(path, "adCampaigns"):
		a.nextID++
		a.campaigns[body.Name] = a.nextID
		groupID, _ := strconv.Atoi(strings.TrimPrefix(body.CampaignGroup, "urn:li:sponsoredCampaignGroup:"))
		a.campaignGroup[a.nextID] = groupID
		a.campaignPOSTs = append(a.campaignPOSTs, body.Name)
		if a.failFirstCampaignPOST {
			a.failFirstCampaignPOST = false
			http.Error(w, "upstream timeout", http.StatusInternalServerError)
			return
		}
		w.Header().Set("x-restli-id", "urn:li:sponsoredCampaign:"+strconv.Itoa(a.nextID))
		_, _ = io.WriteString(w, `{}`)
	case strings.Contains(path, "posts"):
		_, _ = io.WriteString(w, `{"id":"urn:li:share:300"}`)
	case strings.Contains(path, "creatives"):
		_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCreative:400"}`)
	default:
		http.Error(w, "unexpected POST "+path, http.StatusBadRequest)
	}
}

func (a *editionAccount) posts() (groups, campaigns []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.groupPOSTs...), append([]string(nil), a.campaignPOSTs...)
}

// editionInput is validCampaignInput for one edition of a year-less "KubeCon Europe".
func editionInput(briefID, year string) CampaignInput {
	in := validCampaignInput()
	in.EventName = "KubeCon Europe"
	in.BriefID = briefID
	in.EditionYear = year
	return in
}

const (
	brief2027 = "3f2a9c1b-7d4e-4a11-9b2c-0e5f6a7b8c9d"
	brief2028 = "8c0d4e2f-1a3b-4c5d-8e9f-a0b1c2d3e4f5"
)

// TestCreateCampaign_EditionsGetTheirOwnNames: the 2027 and 2028 editions of a year-less event
// name get different campaign group and campaign names (#721), so the 2028 create neither finds
// the 2027 group nor reuses the 2027 campaign, which it did when both were "Events | KubeCon
// Europe | tlf".
func TestCreateCampaign_EditionsGetTheirOwnNames(t *testing.T) {
	a, srv := newEditionAccount(t)
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))

	first, err := c.CreateCampaign(context.Background(), editionInput(brief2027, "2027"))
	if err != nil {
		t.Fatalf("2027 create: %v", err)
	}
	second, err := c.CreateCampaign(context.Background(), editionInput(brief2028, "2028"))
	if err != nil {
		t.Fatalf("2028 create: %v", err)
	}

	if want := "Events | KubeCon Europe 2027 | tlf | 3f2a9c1b7d4e"; first.CampaignGroupName != want {
		t.Errorf("2027 group = %q, want %q", first.CampaignGroupName, want)
	}
	if want := "Events | KubeCon Europe 2028 | tlf | 8c0d4e2f1a3b"; second.CampaignGroupName != want {
		t.Errorf("2028 group = %q, want %q", second.CampaignGroupName, want)
	}
	if want := "Events | KubeCon Europe 2027 | NA | Traffic | Prospecting | Static | tlf | MoFU"; first.CampaignName != want {
		t.Errorf("2027 campaign = %q, want %q", first.CampaignName, want)
	}
	if want := "Events | KubeCon Europe 2028 | NA | Traffic | Prospecting | Static | tlf | MoFU"; second.CampaignName != want {
		t.Errorf("2028 campaign = %q, want %q", second.CampaignName, want)
	}
	groups, campaigns := a.posts()
	if len(groups) != 2 || len(campaigns) != 2 {
		t.Fatalf("group POSTs %q, campaign POSTs %q; want one of each per edition", groups, campaigns)
	}
	if first.CampaignID == second.CampaignID || first.CampaignGroupID == second.CampaignGroupID {
		t.Errorf("2028 bound group %s / campaign %s, 2027 is %s / %s: want its own", second.CampaignGroupID, second.CampaignID, first.CampaignGroupID, first.CampaignID)
	}
	if !second.CampaignCreated || !second.BidApplied {
		t.Errorf("2028 result reports a reused campaign (created %v, bid applied %v), want one it created", second.CampaignCreated, second.BidApplied)
	}
}

// TestCreateCampaign_BriefsWithoutAYearStayApart: with no edition year to tell them apart (a slug
// and dates naming none), two briefs for one event still get their own groups through the brief
// id alone, so the second never reuses the first's campaign, whose name is the same.
func TestCreateCampaign_BriefsWithoutAYearStayApart(t *testing.T) {
	a, srv := newEditionAccount(t)
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))

	first, err := c.CreateCampaign(context.Background(), editionInput(brief2027, ""))
	if err != nil {
		t.Fatalf("first brief: %v", err)
	}
	second, err := c.CreateCampaign(context.Background(), editionInput(brief2028, ""))
	if err != nil {
		t.Fatalf("second brief: %v", err)
	}
	if first.CampaignName != second.CampaignName {
		t.Fatalf("campaign names %q and %q differ; this test is about briefs whose names match", first.CampaignName, second.CampaignName)
	}
	if want := "Events | KubeCon Europe | tlf | 8c0d4e2f1a3b"; second.CampaignGroupName != want {
		t.Errorf("second group = %q, want %q", second.CampaignGroupName, want)
	}
	groups, campaigns := a.posts()
	if len(groups) != 2 || len(campaigns) != 2 || first.CampaignGroupID == second.CampaignGroupID || first.CampaignID == second.CampaignID {
		t.Errorf("group POSTs %q, campaign POSTs %q, groups %s/%s, campaigns %s/%s; want each brief its own group and campaign",
			groups, campaigns, first.CampaignGroupID, second.CampaignGroupID, first.CampaignID, second.CampaignID)
	}
}

// TestCreateCampaign_RetryFindsItsOwnEditionCampaign: the names are the retry key, and they come
// from the brief, so a retry of an in-flight create composes the same group and campaign names and
// finds its own: the first attempt's campaign POST is committed but answered 500 (ambiguous), and
// the retry reuses that campaign under that group instead of creating a second one.
func TestCreateCampaign_RetryFindsItsOwnEditionCampaign(t *testing.T) {
	a, srv := newEditionAccount(t)
	a.failFirstCampaignPOST = true
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
	in := editionInput(brief2027, "2027")

	partial, err := c.CreateCampaign(context.Background(), in)
	if err == nil || partial == nil || partial.CampaignID != "" || partial.CampaignGroupID == "" {
		t.Fatalf("first attempt = %+v, %v; want an UNCONFIRMED campaign partial carrying the group", partial, err)
	}
	retry, err := c.CreateCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	groups, campaigns := a.posts()
	if len(groups) != 1 || len(campaigns) != 1 {
		t.Fatalf("group POSTs %q, campaign POSTs %q; want the retry to create neither again", groups, campaigns)
	}
	if retry.CampaignGroupID != partial.CampaignGroupID || retry.CampaignGroupName != partial.CampaignGroupName {
		t.Errorf("retry group %s %q, first attempt's %s %q: want the same", retry.CampaignGroupID, retry.CampaignGroupName, partial.CampaignGroupID, partial.CampaignGroupName)
	}
	if retry.CampaignName != partial.CampaignName || retry.CampaignID == "" {
		t.Errorf("retry campaign %s %q, first attempt named %q: want that campaign, found by name", retry.CampaignID, retry.CampaignName, partial.CampaignName)
	}
	if retry.CampaignCreated {
		t.Errorf("retry reports it created campaign %s; want the in-flight one reused", retry.CampaignID)
	}
}
