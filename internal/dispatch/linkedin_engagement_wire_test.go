// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// withLIObjective adds "objective":"<objective>" to a linkedInConfig fixture.
func withLIObjective(t *testing.T, cfg json.RawMessage, objective string) json.RawMessage {
	t.Helper()
	const head = `{"linkedInConfig":{`
	if !strings.HasPrefix(string(cfg), head) {
		t.Fatalf("fixture does not start with %s", head)
	}
	return json.RawMessage(head + `"objective":"` + objective + `",` + strings.TrimPrefix(string(cfg), head))
}

// assertLIEngagementCampaign checks a campaign POST body is the #836 Engagement plan for format.
func assertLIEngagementCampaign(t *testing.T, body map[string]any, format string) {
	t.Helper()
	if body["format"] != format || body["objectiveType"] != "ENGAGEMENT" || body["optimizationTargetType"] != "MAX_CLICK" || body["costType"] != "CPM" {
		t.Fatalf("campaign POST format=%v objectiveType=%v optimizationTargetType=%v costType=%v, want %s/ENGAGEMENT/MAX_CLICK/CPM",
			body["format"], body["objectiveType"], body["optimizationTargetType"], body["costType"], format)
	}
	if _, has := body["unitCost"]; has {
		t.Errorf("unitCost sent for an automatic Engagement create: %v", body["unitCost"])
	}
	if name, _ := body["name"].(string); !strings.Contains(name, " | Engagement | ") {
		t.Errorf("campaign name %q lacks the Engagement segment", name)
	}
}

// TestLinkedIn_EngagementVideoReachesTheWire (#836): a video create's provider-format selection
// keeps the Engagement plan — SINGLE_VIDEO with ENGAGEMENT / MAX_CLICK / CPM and no unitCost.
func TestLinkedIn_EngagementVideoReachesTheWire(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsVideoEnabled, "true")
	api := newLIVideoAPI(t)
	d := newLIVideoDispatcher(api, liMP4Asset(), nil)
	cfg := withLIObjective(t, liImageConfig(liVariant(`"videoAssetId":"`+msAssetID+`"`)), "engagement")
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	var body map[string]any
	for _, c := range api.find("POST /adAccounts/") {
		if strings.Contains(c.path, "/adCampaigns?") {
			body = decodeJSON(t, c.body)
		}
	}
	if body == nil {
		t.Fatal("no campaign was created")
	}
	assertLIEngagementCampaign(t, body, "SINGLE_VIDEO")
}

// TestLinkedIn_EngagementCarouselReachesTheWire (#836): likewise for a carousel create — CAROUSEL
// with ENGAGEMENT / MAX_CLICK / CPM and no unitCost.
func TestLinkedIn_EngagementCarouselReachesTheWire(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsCarouselEnabled, "true")
	api := newLIImageAPI(t)
	d := newLIImageDispatcher(api, liCarouselAssets(t), nil)
	cfg := withLIObjective(t, liCarouselConfig("", liCard(msAssetID, ""), liCard(liCarouselAssetB, "")), "engagement")
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if len(api.campaigns) != 1 {
		t.Fatalf("campaign bodies = %v, want one", api.campaigns)
	}
	assertLIEngagementCampaign(t, api.campaigns[0], "CAROUSEL")
}
