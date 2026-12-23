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

// TestValidateEngagement pins #836's decision: ENGAGEMENT for image, video (FormatSingleImage) and
// carousel, automatic only, no target cost; never for a text ad or a boosted post.
func TestValidateEngagement(t *testing.T) {
	for _, tc := range []struct {
		name               string
		format             string
		manual, targetCost float64
		want               string // "" accepted
	}{
		{"image or video", FormatSingleImage, 0, 0, ""},
		{"carousel", FormatCarousel, 0, 0, ""},
		{"text ad", FormatText, 0, 0, `not for format "text"`},
		{"boost", FormatBoost, 0, 0, `not for format "boost"`},
		{"manual bid", FormatSingleImage, 4.5, 0, "automatic bidding (MAX_CLICK) only"},
		{"target cost", FormatCarousel, 0, 10, "remove targetAmount"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateEngagement(tc.format, tc.manual, tc.targetCost)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrEngagementInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want ErrEngagementInvalid containing %q, got %v", tc.want, err)
			}
		})
	}
}

// TestCampaignBiddingFor pins the wire fields per format: ENGAGEMENT for image, video and carousel
// is LinkedIn's "Engagement clicks" (MAX_CLICK, CPM, no unitCost); a document keeps MAX_REACH; every
// other objective is campaignBidding's, unchanged.
func TestCampaignBiddingFor(t *testing.T) {
	for _, tc := range []struct {
		name, objective, format        string
		objectiveType, target, segment string
	}{
		{"image engagement", ObjectiveEngagement, FormatSingleImage, ObjectiveEngagement, OptimizationTargetMaxClick, "Engagement"},
		{"carousel engagement", ObjectiveEngagement, FormatCarousel, ObjectiveEngagement, OptimizationTargetMaxClick, "Engagement"},
		{"document engagement unchanged", ObjectiveEngagement, FormatDocument, ObjectiveEngagement, OptimizationTargetMaxReach, "Engagement"},
		{"image traffic unchanged", ObjectiveWebsiteVisit, FormatSingleImage, ObjectiveWebsiteVisit, OptimizationTargetMaxClick, "Traffic"},
		{"carousel lead gen unchanged", ObjectiveLeadGeneration, FormatCarousel, ObjectiveLeadGeneration, OptimizationTargetMaxLead, "Leads"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := campaignBiddingFor(0, tc.objective, tc.format)
			if err != nil {
				t.Fatal(err)
			}
			if plan.objectiveType != tc.objectiveType || plan.optimizationTarget != tc.target || plan.nameObjective != tc.segment ||
				plan.fields["optimizationTargetType"] != tc.target || plan.fields["costType"] != costTypeCPM {
				t.Fatalf("plan = %+v, want %s / %s / CPM named %s", plan, tc.objectiveType, tc.target, tc.segment)
			}
			if _, has := plan.fields["unitCost"]; has {
				t.Errorf("automatic plan sends unitCost: %+v", plan.fields)
			}
		})
	}
	if _, err := campaignBiddingFor(4.5, ObjectiveEngagement, FormatSingleImage); !errors.Is(err, ErrEngagementInvalid) {
		t.Errorf("manual image engagement = %v, want ErrEngagementInvalid", err)
	}
}

// TestFindCampaignByNameInGroup_EngagementReusesOnlyMaxClick: a same-name ENGAGEMENT campaign is
// reused for an image, video or carousel engagement create only when it reports MAX_CLICK; another
// target LinkedIn allows under ENGAGEMENT, or none reported, aborts. A document's MAX_REACH request
// keeps the pre-#836 rule (an unreported target is reused).
func TestFindCampaignByNameInGroup_EngagementReusesOnlyMaxClick(t *testing.T) {
	const name = "Events | KubeCon | NA | Engagement | Prospecting | Image | tlf | MoFU"
	for label, tc := range map[string]struct {
		want, reported, objective string
		wantErr                   bool
	}{
		// MAX_CLICK is Website visits' target too, so an unreported objective cannot confirm Engagement.
		"max click refuses an unreported objective": {want: OptimizationTargetMaxClick, reported: `,"optimizationTargetType":"MAX_CLICK"`, objective: "-", wantErr: true},
		"max click reuses max click":                {want: OptimizationTargetMaxClick, reported: `,"optimizationTargetType":"MAX_CLICK"`},
		"max click refuses target cost":             {want: OptimizationTargetMaxClick, reported: `,"optimizationTargetType":"TARGET_COST_PER_CLICK"`, wantErr: true},
		"max click refuses cost cap":                {want: OptimizationTargetMaxClick, reported: `,"optimizationTargetType":"CAP_COST_AND_MAXIMIZE_CLICKS"`, wantErr: true},
		"max click refuses manual NONE":             {want: OptimizationTargetMaxClick, reported: `,"optimizationTargetType":"NONE"`, wantErr: true},
		"max click refuses unreported":              {want: OptimizationTargetMaxClick, reported: ``, wantErr: true},
		"document max reach keeps unreported":       {want: OptimizationTargetMaxReach, reported: ``},
	} {
		t.Run(label, func(t *testing.T) {
			objective := `,"objectiveType":"ENGAGEMENT"`
			if tc.objective == "-" {
				objective = ""
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"elements":[{"name":"`+name+`","status":"PAUSED","id":"urn:li:sponsoredCampaign:200","campaignGroup":"urn:li:sponsoredCampaignGroup:555"`+objective+tc.reported+`}],"metadata":{"nextPageToken":""}}`)
			}))
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
			id, err := c.findCampaignByNameInGroup(context.Background(), "adAccounts/123456789/adCampaigns", name, "555", ObjectiveEngagement, tc.want, "", "", "")
			if tc.wantErr {
				if err == nil || id != "" || !strings.Contains(err.Error(), "not MAX_CLICK") {
					t.Fatalf("id=%q err=%v, want a bidding abort", id, err)
				}
				return
			}
			if err != nil || id != "200" {
				t.Fatalf("id=%q err=%v, want 200", id, err)
			}
		})
	}
}
