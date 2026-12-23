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

// TestValidateVideoViews pins #1000's rules: a video create only, automatic only, no target cost.
func TestValidateVideoViews(t *testing.T) {
	for _, tc := range []struct {
		name               string
		format             string
		video              bool
		manual, targetCost float64
		want               string // "" accepted
	}{
		{"video", FormatSingleImage, true, 0, 0, ""},
		{"image", FormatSingleImage, false, 0, 0, "video ads only"},
		{"carousel", FormatCarousel, false, 0, 0, "video ads only"},
		{"text", FormatText, false, 0, 0, "video ads only"},
		{"document", FormatDocument, false, 0, 0, "video ads only"},
		{"boost", FormatBoost, false, 0, 0, "video ads only"},
		{"manual bid", FormatSingleImage, true, 4.5, 0, "automatic bidding (MAX_VIDEO_VIEW) only"},
		{"target cost", FormatSingleImage, true, 0, 10, "remove targetAmount"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateVideoViews(tc.format, tc.video, tc.manual, tc.targetCost)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrVideoViewsInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want ErrVideoViewsInvalid containing %q, got %v", tc.want, err)
			}
		})
	}
}

// TestVideoViewsBidding pins the wire fields: VIDEO_VIEW (singular), MAX_VIDEO_VIEW, costType CPV,
// no unitCost, name segment Video Views.
func TestVideoViewsBidding(t *testing.T) {
	plan := videoViewsBidding()
	if plan.objectiveType != "VIDEO_VIEW" || plan.optimizationTarget != "MAX_VIDEO_VIEW" || plan.nameObjective != "Video Views" ||
		plan.fields["optimizationTargetType"] != "MAX_VIDEO_VIEW" || plan.fields["costType"] != "CPV" {
		t.Fatalf("plan = %+v, want VIDEO_VIEW / MAX_VIDEO_VIEW / CPV named Video Views", plan)
	}
	if _, has := plan.fields["unitCost"]; has {
		t.Errorf("automatic plan sends unitCost: %+v", plan.fields)
	}
}

// TestCreateCampaign_VideoViewsRefusalsSendNothing: an image create and a manual bid under
// VIDEO_VIEW are refused before any POST.
func TestCreateCampaign_VideoViewsRefusalsSendNothing(t *testing.T) {
	for label, bid := range map[string]float64{"image create": 0, "manual image create": 4.5} {
		t.Run(label, func(t *testing.T) {
			srv, _, posts := biddingCreateServer(t)
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
			in := biddingCreateInput(bid)
			in.Objective = ObjectiveVideoView
			res, err := c.CreateCampaign(context.Background(), in)
			if !errors.Is(err, ErrVideoViewsInvalid) || !strings.Contains(err.Error(), "video ads only") {
				t.Fatalf("err = %v, want ErrVideoViewsInvalid (video ads only)", err)
			}
			if res != nil || posts() != 0 {
				t.Fatalf("result %+v, %d mutating requests; want nil and none", res, posts())
			}
		})
	}
}

// TestCreateCampaign_VideoViewsRefusesAnAwarenessGoal: an awarenessGoal on a VIDEO_VIEW create is
// refused before any POST, not dropped (PR #1004 review).
func TestCreateCampaign_VideoViewsRefusesAnAwarenessGoal(t *testing.T) {
	srv, _, posts := biddingCreateServer(t)
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
	in := biddingCreateInput(0)
	in.Objective, in.AwarenessGoal = ObjectiveVideoView, AwarenessGoalReach
	res, err := c.CreateCampaign(context.Background(), in)
	if !errors.Is(err, ErrBrandAwarenessInvalid) || !strings.Contains(err.Error(), "used only with objective BRAND_AWARENESS") {
		t.Fatalf("err = %v, want the awarenessGoal refusal", err)
	}
	if res != nil || posts() != 0 {
		t.Fatalf("result %+v, %d mutating requests; want nil and none", res, posts())
	}
}

// TestFindCampaignByNameInGroup_VideoViewsReusesOnlyMaxVideoView: a same-name VIDEO_VIEW campaign
// is reused only when it reports VIDEO_VIEW and MAX_VIDEO_VIEW; a target cost, a cost cap, manual
// bidding, or nothing reported, aborts.
func TestFindCampaignByNameInGroup_VideoViewsReusesOnlyMaxVideoView(t *testing.T) {
	const name = "Events | KubeCon | NA | Video Views | Prospecting | Video | tlf | MoFU"
	for label, tc := range map[string]struct {
		reported, objective string
		wantErr             bool
	}{
		"reuses max video view":        {reported: `,"optimizationTargetType":"MAX_VIDEO_VIEW"`},
		"refuses target cost":          {reported: `,"optimizationTargetType":"TARGET_COST_PER_VIDEO_VIEW"`, wantErr: true},
		"refuses cost cap":             {reported: `,"optimizationTargetType":"CAP_COST_AND_MAXIMIZE_VIDEO_VIEWS"`, wantErr: true},
		"refuses manual NONE":          {reported: `,"optimizationTargetType":"NONE"`, wantErr: true},
		"refuses unreported target":    {reported: ``, wantErr: true},
		"refuses unreported objective": {reported: `,"optimizationTargetType":"MAX_VIDEO_VIEW"`, objective: "-", wantErr: true},
	} {
		t.Run(label, func(t *testing.T) {
			objective := `,"objectiveType":"VIDEO_VIEW"`
			if tc.objective == "-" {
				objective = ""
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"elements":[{"name":"`+name+`","status":"PAUSED","id":"urn:li:sponsoredCampaign:200","campaignGroup":"urn:li:sponsoredCampaignGroup:555"`+objective+tc.reported+`}],"metadata":{"nextPageToken":""}}`)
			}))
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
			id, err := c.findCampaignByNameInGroup(context.Background(), "adAccounts/123456789/adCampaigns", name, "555", ObjectiveVideoView, OptimizationTargetMaxVideoView, "", "", "")
			if tc.wantErr {
				if err == nil || id != "" || !strings.Contains(err.Error(), "not MAX_VIDEO_VIEW") {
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
