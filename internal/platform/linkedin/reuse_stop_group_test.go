// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// TestCreateCampaign_ReuseStopLeavesTheGroupScheduleAlone (PR #849 review): a create that will
// stop for reconciliation because it found a same-name campaign — caller targeting, caller job
// functions or an explicit location facet — looks the campaign up BEFORE widening the reused
// group, so a group that ends before the requested end is never PARTIAL_UPDATEd by a create that
// then adds nothing. A create without caller targeting still widens the group and reuses the
// campaign.
func TestCreateCampaign_ReuseStopLeavesTheGroupScheduleAlone(t *testing.T) {
	for _, tc := range []struct {
		name       string
		targeting  *Targeting
		jobFns     []string
		facet      string
		wantStop   bool
		wantWidens bool
	}{
		{"caller targeting", eventTargeting(), nil, "", true, false},
		{"caller job functions", nil, []string{"urn:li:function:4"}, "", true, false},
		{"explicit locations facet", nil, nil, FacetLocations, true, false},
		{"permanent-only facet", nil, nil, FacetProfileLocations, true, false},
		{"profile only: widens and reuses", nil, nil, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := CampaignInput{
				EventName: "KubeCon", RegistrationURL: "https://events.example.org/kubecon",
				BudgetUSD: 100, StartDate: "2099-01-01", EndDate: "2099-02-01",
				GeoTargets:       []GeoTarget{{Label: "United States", URN: "urn:li:geo:103644278"}},
				TargetingProfile: "cloud-native",
				Variants:         []CreativeVariant{{IntroText: "Join us", Headline: "KubeCon 2099"}},
				Project:          "CNCF",
				Targeting:        tc.targeting,
				JobFunctions:     tc.jobFns,
				LocationFacet:    tc.facet,
			}
			plan, err := campaignBidding(0, "")
			if err != nil {
				t.Fatal(err)
			}
			campaignName := buildCampaignName("KubeCon", plan.nameObjective, "CNCF", in)
			groupName := campaignGroupName("KubeCon", "CNCF", in)
			var mu sync.Mutex
			var groupUpdates, writes int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "adCampaignGroups/100"):
					// The reused group ends well before the requested 2099-02-01 end until it is widened.
					end := "2000"
					if groupUpdates > 0 {
						end = "99999999999999"
					}
					_, _ = io.WriteString(w, `{"id":100,"runSchedule":{"start":1000,"end":`+end+`}}`)
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "adCampaignGroups"):
					_, _ = io.WriteString(w, `{"elements":[{"name":"`+groupName+`","status":"ACTIVE","id":"urn:li:sponsoredCampaignGroup:100"}],"metadata":{"nextPageToken":""}}`)
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "adCampaigns"):
					_, _ = io.WriteString(w, `{"elements":[{"id":777,"name":"`+campaignName+`","status":"PAUSED","campaignGroup":"urn:li:sponsoredCampaignGroup:100","objectiveType":"`+plan.objectiveType+`","optimizationTargetType":"`+plan.optimizationTarget+`"}],"metadata":{"nextPageToken":""}}`)
				case r.Method == http.MethodGet:
					_, _ = io.WriteString(w, `{"elements":[],"metadata":{"nextPageToken":""}}`)
				case strings.HasSuffix(r.URL.Path, "adCampaignGroups/100"):
					groupUpdates++
					w.WriteHeader(http.StatusNoContent)
				default:
					writes++
					switch {
					case strings.Contains(r.URL.Path, "posts"):
						_, _ = io.WriteString(w, `{"id":"urn:li:share:300"}`)
					case strings.Contains(r.URL.Path, "creatives"):
						_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCreative:400"}`)
					default:
						http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
					}
				}
			}))
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
			res, err := c.CreateCampaign(context.Background(), in)
			mu.Lock()
			defer mu.Unlock()
			if tc.wantStop {
				if err == nil || !strings.Contains(err.Error(), "targeting NOT applied to reused campaign 777") {
					t.Fatalf("want the reuse stop, got %v", err)
				}
				if res == nil || !res.TargetingNotApplied || res.CampaignID != "777" || res.CreativeCount != 0 {
					t.Fatalf("partial = %+v; want campaign 777, TargetingNotApplied, no creative", res)
				}
				if writes != 0 {
					t.Errorf("%d writes below the group for a stopped create", writes)
				}
			} else if err != nil || res.CampaignID != "777" {
				t.Fatalf("profile reuse: res=%+v err=%v", res, err)
			}
			if (groupUpdates > 0) != tc.wantWidens {
				t.Errorf("group PARTIAL_UPDATEs = %d, want widening %v", groupUpdates, tc.wantWidens)
			}
		})
	}
}

// liGroupReuseServer fakes LinkedIn for a create in reused group 100. groupEnd is the group's end
// until a widening write, after which it covers everything; campaignJSON, when non-empty, is the
// same-name campaign every adCampaigns search returns. It counts group writes and the campaign
// searches whose query names campaignName.
type liGroupReuseServer struct {
	mu                         sync.Mutex
	groupUpdates, nameSearches int
	created                    bool
}

func newLIGroupReuseServer(t *testing.T, s *liGroupReuseServer, groupName, campaignName, groupEnd, campaignJSON string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "adCampaignGroups/100"):
			end := groupEnd
			if s.groupUpdates > 0 {
				end = "99999999999999"
			}
			_, _ = io.WriteString(w, `{"id":100,"runSchedule":{"start":1000,"end":`+end+`}}`)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "adCampaignGroups"):
			_, _ = io.WriteString(w, `{"elements":[{"name":"`+groupName+`","status":"ACTIVE","id":"urn:li:sponsoredCampaignGroup:100"}],"metadata":{"nextPageToken":""}}`)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "adCampaigns"):
			if q, _ := url.QueryUnescape(r.URL.RawQuery); strings.Contains(q, campaignName) {
				s.nameSearches++
				if campaignJSON != "" {
					_, _ = io.WriteString(w, `{"elements":[`+campaignJSON+`],"metadata":{"nextPageToken":""}}`)
					return
				}
			}
			_, _ = io.WriteString(w, `{"elements":[],"metadata":{"nextPageToken":""}}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"elements":[],"metadata":{"nextPageToken":""}}`)
		case strings.HasSuffix(r.URL.Path, "adCampaignGroups/100"):
			s.groupUpdates++
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "adCampaigns"):
			s.created = true
			w.Header().Set("x-restli-id", "urn:li:sponsoredCampaign:200")
			_, _ = io.WriteString(w, `{}`)
		case strings.Contains(r.URL.Path, "posts"):
			_, _ = io.WriteString(w, `{"id":"urn:li:share:300"}`)
		case strings.Contains(r.URL.Path, "creatives"):
			_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCreative:400"}`)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func liGroupReuseInput() CampaignInput {
	return CampaignInput{
		EventName: "KubeCon", RegistrationURL: "https://events.example.org/kubecon",
		BudgetUSD: 100, StartDate: "2099-01-01", EndDate: "2099-02-01",
		GeoTargets:       []GeoTarget{{Label: "United States", URN: "urn:li:geo:103644278"}},
		TargetingProfile: "cloud-native",
		Variants:         []CreativeVariant{{IntroText: "Join us", Headline: "KubeCon 2099"}},
		Project:          "CNCF",
	}
}

// TestCreateCampaign_EngagementReuseRefusalLeavesTheGroupAlone (PR #849 review): an image
// Engagement create with no caller targeting, in a reused group that must be widened, finds a
// same-name ENGAGEMENT campaign bidding TARGET_COST_PER_CLICK. The finder's refusal runs before
// the schedule write, so the create fails with no group PARTIAL_UPDATE and nothing created.
func TestCreateCampaign_EngagementReuseRefusalLeavesTheGroupAlone(t *testing.T) {
	in := liGroupReuseInput()
	in.Objective = ObjectiveEngagement
	plan, err := campaignBiddingFor(0, ObjectiveEngagement, FormatSingleImage)
	if err != nil {
		t.Fatal(err)
	}
	campaignName := buildCampaignName("KubeCon", plan.nameObjective, "CNCF", in)
	s := &liGroupReuseServer{}
	srv := newLIGroupReuseServer(t, s, campaignGroupName("KubeCon", "CNCF", in), campaignName, "2000",
		`{"id":777,"name":"`+campaignName+`","status":"PAUSED","campaignGroup":"urn:li:sponsoredCampaignGroup:100","objectiveType":"ENGAGEMENT","optimizationTargetType":"TARGET_COST_PER_CLICK"}`)
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
	res, err := c.CreateCampaign(context.Background(), in)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "not MAX_CLICK") {
		t.Fatalf("want the ENGAGEMENT / MAX_CLICK reuse refusal, got res=%+v err=%v", res, err)
	}
	if s.groupUpdates != 0 || s.created {
		t.Errorf("group PARTIAL_UPDATEs = %d, campaign created = %v; want neither", s.groupUpdates, s.created)
	}
}

// TestCreateCampaign_NoWideningMeansOneCampaignSearch (PR #849 review): when the reused group
// already covers the end, a create with caller targeting does no early lookup, so the same-name
// campaign is searched exactly once (in createSponsoredCampaign) and the event-group lock is not
// held for a second search.
func TestCreateCampaign_NoWideningMeansOneCampaignSearch(t *testing.T) {
	in := liGroupReuseInput()
	in.LocationFacet = FacetProfileLocations
	plan, err := campaignBidding(0, "")
	if err != nil {
		t.Fatal(err)
	}
	campaignName := buildCampaignName("KubeCon", plan.nameObjective, "CNCF", in)
	s := &liGroupReuseServer{}
	srv := newLIGroupReuseServer(t, s, campaignGroupName("KubeCon", "CNCF", in), campaignName, "99999999999999", "")
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
	if _, err := c.CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nameSearches != 1 || s.groupUpdates != 0 || !s.created {
		t.Errorf("campaign searches = %d, group updates = %d, created = %v; want 1, 0, true", s.nameSearches, s.groupUpdates, s.created)
	}
}

// TestEnsureCampaignGroupCoversEndThen_CappedSearchFollowsTheLookup (PR #849 review): the
// same-name lookup (beforeWrite) runs before the capped-sibling search, so a daily-capped lifetime
// campaign that appears while the lookup runs is still seen, and the widening is refused with the
// group untouched.
func TestEnsureCampaignGroupCoversEndThen_CappedSearchFollowsTheLookup(t *testing.T) {
	const capped = `{"id":"urn:li:sponsoredCampaign:901","status":"ACTIVE","campaignGroup":"urn:li:sponsoredCampaignGroup:555","totalBudget":{"amount":"100.00","currencyCode":"USD"},"dailyBudget":{"amount":"20.00","currencyCode":"USD"},"runSchedule":{"start":1000}}`
	g := &groupScheduleServer{end: i64(3_000_000_000_000)}
	c := g.client(t)
	lookups := 0
	beforeWrite := func() error {
		lookups++
		g.mu.Lock()
		g.campaigns = `{"elements":[` + capped + `],"metadata":{"nextPageToken":""}}`
		g.mu.Unlock()
		return nil
	}
	wrote, err := c.ensureCampaignGroupCoversEndThen(context.Background(), "123456789", "555", 4_000_000_000_000, false, beforeWrite)
	assertScheduleRefusal(t, err, `campaign "901"`)
	g.mu.Lock()
	defer g.mu.Unlock()
	if wrote || len(g.patches) != 0 || lookups != 1 {
		t.Fatalf("wrote=%v, %d group writes, %d lookups; want no write and one lookup", wrote, len(g.patches), lookups)
	}
}
