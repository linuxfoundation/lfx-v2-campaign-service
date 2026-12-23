// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestValidateBrandAwareness pins #983's rules: a required goal, image or video with either goal,
// carousel with impressions only, never text, document or boost, automatic only, no target cost.
func TestValidateBrandAwareness(t *testing.T) {
	for _, tc := range []struct {
		name, format, goal string
		manual, targetCost float64
		want               string // "" accepted
	}{
		{"image reach", FormatSingleImage, AwarenessGoalReach, 0, 0, ""},
		{"image impressions", FormatSingleImage, AwarenessGoalImpressions, 0, 0, ""},
		{"carousel impressions", FormatCarousel, AwarenessGoalImpressions, 0, 0, ""},
		{"carousel reach", FormatCarousel, AwarenessGoalReach, 0, 0, "impressions only"},
		{"no goal", FormatSingleImage, "", 0, 0, "requires awarenessGoal"},
		{"unknown goal", FormatSingleImage, "IMPRESSIONS", 0, 0, "requires awarenessGoal"},
		{"text", FormatText, AwarenessGoalImpressions, 0, 0, `not for format "text"`},
		{"document", FormatDocument, AwarenessGoalReach, 0, 0, `not for format "document"`},
		{"boost", FormatBoost, AwarenessGoalReach, 0, 0, `not for format "boost"`},
		{"manual bid", FormatSingleImage, AwarenessGoalReach, 4.5, 0, "automatic bidding only"},
		{"target cost", FormatSingleImage, AwarenessGoalImpressions, 0, 10, "remove targetAmount"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateBrandAwareness(tc.format, tc.goal, tc.manual, tc.targetCost)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrBrandAwarenessInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want ErrBrandAwarenessInvalid containing %q, got %v", tc.want, err)
			}
		})
	}
}

// TestCreateCampaign_BrandAwarenessBody pins the campaign POST for each goal: objectiveType
// BRAND_AWARENESS, the goal's optimizationTargetType (MAX_IMPRESSION singular, per the API enum
// tables), costType CPM, no unitCost, name segment Awareness, and the recorded strategy.
func TestCreateCampaign_BrandAwarenessBody(t *testing.T) {
	for _, tc := range []struct{ goal, target string }{
		{AwarenessGoalReach, OptimizationTargetMaxReach},
		{AwarenessGoalImpressions, "MAX_IMPRESSION"},
	} {
		t.Run(tc.goal, func(t *testing.T) {
			srv, body, _ := biddingCreateServer(t)
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
			in := biddingCreateInput(0)
			in.Objective = ObjectiveBrandAwareness
			in.AwarenessGoal = tc.goal
			res, err := c.CreateCampaign(context.Background(), in)
			if err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			b := body()
			if b["objectiveType"] != "BRAND_AWARENESS" || b["optimizationTargetType"] != tc.target || b["costType"] != "CPM" {
				t.Fatalf("campaign POST = %v / %v / %v, want BRAND_AWARENESS / %s / CPM", b["objectiveType"], b["optimizationTargetType"], b["costType"], tc.target)
			}
			if _, has := b["unitCost"]; has {
				t.Errorf("automatic brand awareness create sent unitCost: %v", b["unitCost"])
			}
			if !strings.Contains(res.CampaignName, "| Awareness |") {
				t.Errorf("campaign name %q lacks the Awareness segment", res.CampaignName)
			}
			if res.ObjectiveType != ObjectiveBrandAwareness || res.OptimizationTarget != tc.target {
				t.Errorf("recorded %s / %s, want BRAND_AWARENESS / %s", res.ObjectiveType, res.OptimizationTarget, tc.target)
			}
		})
	}
}

// TestCreateCampaign_BrandAwarenessRefusalsSendNothing: a missing goal, a goal with another
// objective, carousel reach and a manual bid are each refused before any POST.
func TestCreateCampaign_BrandAwarenessRefusalsSendNothing(t *testing.T) {
	for label, tc := range map[string]struct {
		objective, goal, format string
		bid                     float64
		want                    string
	}{
		"no goal":                     {ObjectiveBrandAwareness, "", "", 0, "requires awarenessGoal"},
		"goal with another objective": {ObjectiveWebsiteVisit, AwarenessGoalReach, "", 0, "used only with objective BRAND_AWARENESS"},
		"goal with no objective":      {"", AwarenessGoalImpressions, "", 0, "used only with objective BRAND_AWARENESS"},
		"carousel reach":              {ObjectiveBrandAwareness, AwarenessGoalReach, FormatCarousel, 0, "impressions only"},
		"manual bid":                  {ObjectiveBrandAwareness, AwarenessGoalReach, "", 4.5, "automatic bidding only"},
	} {
		t.Run(label, func(t *testing.T) {
			srv, _, posts := biddingCreateServer(t)
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
			in := biddingCreateInput(tc.bid)
			in.Objective, in.AwarenessGoal, in.Format = tc.objective, tc.goal, tc.format
			res, err := c.CreateCampaign(context.Background(), in)
			if !errors.Is(err, ErrBrandAwarenessInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrBrandAwarenessInvalid containing %q", err, tc.want)
			}
			if res != nil || posts() != 0 {
				t.Fatalf("result %+v, %d mutating requests; want nil and none", res, posts())
			}
		})
	}
}

// TestFindCampaignByNameInGroup_BrandAwarenessReusesOnlyTheSameGoal: reach and impressions share
// the Awareness name segment and are both automatic, so a same-name campaign is reused only when it
// reports BRAND_AWARENESS and exactly the requested goal; anything else, or nothing reported,
// aborts rather than reuse or duplicate.
func TestFindCampaignByNameInGroup_BrandAwarenessReusesOnlyTheSameGoal(t *testing.T) {
	const name = "Events | KubeCon | NA | Awareness | Prospecting | Image | tlf | MoFU"
	for label, tc := range map[string]struct {
		want, reported, objective string
		wantErr                   bool
	}{
		"reach reuses reach":                 {want: OptimizationTargetMaxReach, reported: `,"optimizationTargetType":"MAX_REACH"`},
		"impressions reuses impressions":     {want: OptimizationTargetMaxImpression, reported: `,"optimizationTargetType":"MAX_IMPRESSION"`},
		"reach refuses impressions":          {want: OptimizationTargetMaxReach, reported: `,"optimizationTargetType":"MAX_IMPRESSION"`, wantErr: true},
		"impressions refuses reach":          {want: OptimizationTargetMaxImpression, reported: `,"optimizationTargetType":"MAX_REACH"`, wantErr: true},
		"reach refuses manual NONE":          {want: OptimizationTargetMaxReach, reported: `,"optimizationTargetType":"NONE"`, wantErr: true},
		"reach refuses unreported target":    {want: OptimizationTargetMaxReach, reported: ``, wantErr: true},
		"reach refuses unreported objective": {want: OptimizationTargetMaxReach, reported: `,"optimizationTargetType":"MAX_REACH"`, objective: "-", wantErr: true},
	} {
		t.Run(label, func(t *testing.T) {
			objective := `,"objectiveType":"BRAND_AWARENESS"`
			if tc.objective == "-" {
				objective = ""
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"elements":[{"name":"`+name+`","status":"PAUSED","id":"urn:li:sponsoredCampaign:200","campaignGroup":"urn:li:sponsoredCampaignGroup:555"`+objective+tc.reported+`}],"metadata":{"nextPageToken":""}}`)
			}))
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
			id, err := c.findCampaignByNameInGroup(context.Background(), "adAccounts/123456789/adCampaigns", name, "555", ObjectiveBrandAwareness, tc.want, "", "", "")
			if tc.wantErr {
				if err == nil || id != "" || !strings.Contains(err.Error(), "not created for this goal") {
					t.Fatalf("id=%q err=%v, want a goal abort", id, err)
				}
				return
			}
			if err != nil || id != "200" {
				t.Fatalf("id=%q err=%v, want 200", id, err)
			}
		})
	}
}
