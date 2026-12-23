// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"strings"
	"testing"
)

// G15: content label exclusions, sent as negative CONTENT_LABEL campaign criteria on Display and
// Demand Gen and refused on every other channel before anything is sent.

func TestValidateContentLabelExclusions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kind   string
		labels []string
		want   []string // the types sent, when accepted
		err    string   // the refusal, when refused
	}{
		{"none anywhere", campaignKindSearch, nil, nil, ""},
		{"display", campaignKindDisplay, []string{"SEXUALLY_SUGGESTIVE", "TRAGEDY"}, []string{"SEXUALLY_SUGGESTIVE", "TRAGEDY"}, ""},
		{"demand gen, trimmed, lower case, repeat collapsed", campaignKindDemandGen, []string{" social_issues ", "SOCIAL_ISSUES", "VIDEO_RATING_DV_MA"}, []string{"SOCIAL_ISSUES", "VIDEO_RATING_DV_MA"}, ""},
		{"performance max", campaignKindPerformanceMax, []string{"TRAGEDY"}, nil, "excludedContentLabels are not supported on PerformanceMax Campaign"},
		{"search", campaignKindSearch, []string{"TRAGEDY"}, nil, "excludedContentLabels are not supported on Search Campaign"},
		{"video", campaignKindVideo, []string{"TRAGEDY"}, nil, "excludedContentLabels are not supported"},
		{"unknown label", campaignKindDisplay, []string{"GAMBLING"}, nil, `excluded content label "GAMBLING" must be one of`},
		{"brand suitability label", campaignKindDisplay, []string{"BRAND_SUITABILITY_POLITICS"}, nil, "must be one of"},
		{"unspecified", campaignKindDisplay, []string{"UNSPECIFIED"}, nil, "must be one of"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateContentLabelExclusions(tc.kind, tc.labels)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("labels = %+v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i].Type != tc.want[i] {
					t.Fatalf("labels = %+v, want %v", got, tc.want)
				}
			}
		})
	}
}

// The labels reach the Display campaign's criteria batch as negative contentLabel criteria, and
// the step says so.
func TestCreateDisplayCampaign_ContentLabelExclusions(t *testing.T) {
	rig, c, base := newDisplayRig(t, displayImages(t), nil)
	in := displayInput(base)
	in.ExcludedContentLabels = []string{"TRAGEDY", "PROFANITY"}
	res, err := c.CreateDisplayCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	got := rig.sent("campaignCriteria:mutate")
	if len(got) != 1 {
		t.Fatalf("campaign criteria mutates = %v, want 1", got)
	}
	sameJSON(t, got[0], `{"operations":[`+
		`{"create":{"campaign":"customers/1234567890/campaigns/222","negative":true,"contentLabel":{"type":"TRAGEDY"}}},`+
		`{"create":{"campaign":"customers/1234567890/campaigns/222","negative":true,"contentLabel":{"type":"PROFANITY"}}}]}`)
	found := false
	for _, s := range res.Steps {
		if strings.Contains(s, "2 content label exclusion(s)") {
			found = true
		}
	}
	if !found {
		t.Errorf("steps = %q, want the content label exclusions named", res.Steps)
	}
}

// On Demand Gen they go in the campaign-level criteria batch beside the schedules and devices.
func TestCreateDemandGenCampaign_ContentLabelExclusions(t *testing.T) {
	cap := &parityCapture{}
	srv := demandGenTLSServer(t, cap.handler(t))
	c := demandGenClient(t, srv)
	in := demandGenInput()
	in.ExcludedContentLabels = []string{"LIVE_STREAMING_VIDEO"}
	if _, err := c.CreateDemandGenCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateDemandGenCampaign: %v", err)
	}
	_, bodies := cap.recorded()
	want := `{"operations":[{"create":{"campaign":"customers/1234567890/campaigns/222","negative":true,"contentLabel":{"type":"LIVE_STREAMING_VIDEO"}}}]}`
	if got := bodies["campaignCriteria:mutate"]; got != want {
		t.Errorf("campaign criteria body\n got %s\nwant %s", got, want)
	}
}

// Off Display and Demand Gen the shared preflight refuses them before anything is sent.
func TestValidateCampaignInputKind_ContentLabelsOnPerformanceMax(t *testing.T) {
	c := NewClient(testCreds(), testAccount())
	in := demandGenInput()
	in.ExcludedContentLabels = []string{"TRAGEDY"}
	err := c.ValidateCampaignInputKind(CampaignKindPerformanceMax, in)
	if err == nil || !strings.Contains(err.Error(), "excludedContentLabels are not supported on PerformanceMax Campaign") {
		t.Fatalf("err = %v, want the Performance Max refusal", err)
	}
}
