// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"testing"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// redditExtendedFixture gives each of the nine #868 fields, and those Meta adds (#987, #1201, #1204), a distinct value, so a dropped or
// swapped line in either mapper fails.
func redditExtendedFixture() *model.CampaignMetrics {
	i := func(v int64) *int64 { return &v }
	f := 2.5
	return &model.CampaignMetrics{
		CampaignID: "t2_c1", Impressions: 1000, Clicks: 10,
		Reach: i(400), Frequency: &f, EngagedClicks: i(7), VideoStarted: i(300),
		VideoWatched3Seconds: i(250), VideoWatched25Percent: i(200), VideoWatched50Percent: i(150),
		VideoWatched75Percent: i(100), VideoWatched100Percent: i(50),
		LandingPageViews: i(31), Leads: i(4), ThruPlays: i(22), // Meta (#987, #1201)
		Results: i(188), ResultIndicator: "actions:link_click", CostPerResultMicros: i(1250000), // Meta (#1204)
	}
}

func checkRedditExtendedWire(t *testing.T, path string, got *briefs.CampaignMetrics) {
	t.Helper()
	ints := map[string]struct {
		got  *int64
		want int64
	}{
		"reach": {got.Reach, 400}, "engaged_clicks": {got.EngagedClicks, 7}, "video_started": {got.VideoStarted, 300},
		"video_watched_3_seconds": {got.VideoWatched3Seconds, 250}, "video_watched_25_percent": {got.VideoWatched25Percent, 200},
		"video_watched_50_percent": {got.VideoWatched50Percent, 150}, "video_watched_75_percent": {got.VideoWatched75Percent, 100},
		"video_watched_100_percent": {got.VideoWatched100Percent, 50}, "landing_page_views": {got.LandingPageViews, 31}, "leads": {got.Leads, 4},
		"thruplays": {got.Thruplays, 22}, "results": {got.Results, 188}, "cost_per_result_micros": {got.CostPerResultMicros, 1250000},
	}
	for name, c := range ints {
		if c.got == nil || *c.got != c.want {
			t.Errorf("%s: %s = %v, want %d", path, name, c.got, c.want)
		}
	}
	if got.ResultIndicator == nil || *got.ResultIndicator != "actions:link_click" {
		t.Errorf("%s: result_indicator = %v", path, got.ResultIndicator)
	}
	if got.Frequency == nil || *got.Frequency != 2.5 {
		t.Errorf("%s: frequency = %v, want 2.5", path, got.Frequency)
	}
}

// #868: the Reddit reach, frequency, engaged-click and video counters reach the campaign metrics
// response on both the single-campaign read and the brief-wide fan-out.
func TestRedditExtendedMetrics_ReachBothResponses(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "t2_c1", Status: model.CampaignStatusCreated, Version: 1,
	}
	single, err := newMetricsService(camp, &metricsOnlyDispatcher{metrics: redditExtendedFixture()}).GetCampaignMetrics(context.Background(),
		&briefs.GetCampaignMetricsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
	if err != nil {
		t.Fatalf("GetCampaignMetrics: %v", err)
	}
	checkRedditExtendedWire(t, "single", single)

	out := renderBriefMetrics("b1", nil, []briefMetricsRow{{
		campaign: camp, metrics: redditExtendedFixture(), window: model.MetricsWindowLast30Days, status: "ok",
	}})
	if len(out.Rows) != 1 || out.Rows[0].Metrics == nil {
		t.Fatalf("brief rows = %+v, want one row with metrics", out.Rows)
	}
	checkRedditExtendedWire(t, "brief", out.Rows[0].Metrics)
}
