// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"errors"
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
