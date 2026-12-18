// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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
