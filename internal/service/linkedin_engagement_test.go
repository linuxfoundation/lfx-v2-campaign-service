// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// #931: LinkedIn engagement reaches both wire shapes field by field, a measured 0 kept, an unread
// field absent, and the whole block absent when nothing was measured.
func TestLinkedInEngagement_ToWire(t *testing.T) {
	views, zero, reach := int64(600), int64(0), int64(250)
	freq := 4.0
	eng := &model.LinkedInEngagement{VideoViews: &views, DocumentCompletions: &zero, Reach: &reach, Frequency: &freq}

	row := toConnAccountMonitorCampaign(model.AccountMonitorRow{Metrics: model.AccountCampaignMetrics{PlatformCampaignID: "1", Engagement: eng}})
	e := row.Engagement
	if e == nil || e.VideoViews == nil || *e.VideoViews != 600 || e.DocumentCompletions == nil || *e.DocumentCompletions != 0 ||
		e.Reach == nil || *e.Reach != 250 || e.Frequency == nil || *e.Frequency != 4 || e.VideoCompletions != nil || e.LandingPageClicks != nil ||
		e.TotalEngagements != nil || e.DocumentFirstQuartileCompletions != nil {
		t.Errorf("monitor engagement = %+v", e)
	}
	*eng.VideoViews = 1
	if *e.VideoViews != 600 {
		t.Error("the wire value aliases the model's")
	}
	for name, m := range map[string]*model.LinkedInEngagement{"nil": nil, "empty": {}} {
		if got := toConnAccountMonitorCampaign(model.AccountMonitorRow{Metrics: model.AccountCampaignMetrics{PlatformCampaignID: "2", Engagement: m}}); got.Engagement != nil {
			t.Errorf("%s: monitor engagement = %+v, want absent", name, got.Engagement)
		}
	}

	perf := creativePerformanceToAPI(&model.CampaignCreativePerformance{
		WindowStart: time.Now(), WindowEnd: time.Now(), ReadAt: time.Now(),
		Creatives: []model.CreativePerformance{
			{CreativeID: "30", Engagement: &model.LinkedInEngagement{TotalEngagements: &views, Reach: &reach, Frequency: &freq}},
			{CreativeID: "31", Engagement: &model.LinkedInEngagement{}},
			{CreativeID: "32"},
		},
	})
	if c := perf.Creatives[0].Engagement; c == nil || c.TotalEngagements == nil || *c.TotalEngagements != 1 || c.Reach == nil || *c.Reach != 250 || c.Frequency == nil || *c.Frequency != 4 || c.VideoViews != nil {
		t.Errorf("creative 30 engagement = %+v", c)
	}
	if perf.Creatives[1].Engagement != nil || perf.Creatives[2].Engagement != nil {
		t.Errorf("unmeasured creatives carry engagement %+v / %+v, want absent", perf.Creatives[1].Engagement, perf.Creatives[2].Engagement)
	}
}

// #1008: new follows and profile clicks reach both wires, a measured 0 included; a block with only
// a member count is still published, and an absent count stays absent.
func TestLinkedInEngagement_MemberCountsToWire(t *testing.T) {
	follows, zero := int64(7), int64(0)
	eng := &model.LinkedInEngagement{MemberFollows: &follows}
	row := toConnAccountMonitorCampaign(model.AccountMonitorRow{Metrics: model.AccountCampaignMetrics{PlatformCampaignID: "1", Engagement: eng}})
	if e := row.Engagement; e == nil || e.MemberFollows == nil || *e.MemberFollows != 7 || e.MemberProfileClicks != nil {
		t.Errorf("monitor engagement = %+v, want follows 7 and profile clicks absent", e)
	}
	perf := creativePerformanceToAPI(&model.CampaignCreativePerformance{
		WindowStart: time.Now(), WindowEnd: time.Now(), ReadAt: time.Now(),
		Creatives: []model.CreativePerformance{{CreativeID: "30", Engagement: &model.LinkedInEngagement{MemberProfileClicks: &zero}}},
	})
	if c := perf.Creatives[0].Engagement; c == nil || c.MemberProfileClicks == nil || *c.MemberProfileClicks != 0 || c.MemberFollows != nil {
		t.Errorf("creative engagement = %+v, want a measured 0 profile clicks and follows absent", c)
	}
}
