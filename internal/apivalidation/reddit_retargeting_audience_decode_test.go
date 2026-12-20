// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	connserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_connections/server"
	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	goahttp "goa.design/goa/v3/http"
)

// decodeRedditRetargetingAudience runs a real create request through the generated HTTP decoder
// (#947).
func decodeRedditRetargetingAudience(t *testing.T, body map[string]any) (*conn.CreateRedditAdsRetargetingAudiencePayload, error) {
	t.Helper()
	mux := goahttp.NewMuxer()
	decode := connserver.DecodeCreateRedditAdsRetargetingAudienceRequest(mux, goahttp.RequestDecoder)
	var routed *http.Request
	connserver.MountCreateRedditAdsRetargetingAudienceHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/projects/cncf/reddit-ads/retargeting-audiences", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if routed == nil {
		t.Fatal("create-reddit-ads-retargeting-audience was not routed")
	}
	return decode(routed)
}

func audienceBody(typ string, extra map[string]any) map[string]any {
	b := map[string]any{"name": "Visitors", "type": typ, "lookback_window_days": 30}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

// The design's enums are exactly the values the reddit package sends, its bounds are the
// platform's widest, and a payload the decoder admits reaches the platform's own rules intact.
func TestRedditRetargetingAudienceDecoder_MirrorsThePlatform(t *testing.T) {
	for _, typ := range reddit.RetargetingAudienceTypes() {
		if _, err := decodeRedditRetargetingAudience(t, audienceBody(typ, nil)); err != nil {
			t.Errorf("decoder refuses type %s, which the platform creates: %v", typ, err)
		}
	}
	p, err := decodeRedditRetargetingAudience(t, audienceBody(reddit.RetargetingTypePixel, map[string]any{
		"conversion_events": reddit.RetargetingConversionEvents(), "lookback_window_days": reddit.MaxPixelLookbackDays,
		"name": "  " + strings.Repeat("é", reddit.MaxRetargetingAudienceNameLen) + " "}))
	if err != nil {
		t.Fatalf("every conversion event: %v", err)
	}
	if _, err := reddit.NormalizeRetargetingAudience(reddit.RetargetingAudience{Name: p.Name, Type: p.Type,
		LookbackWindowDays: p.LookbackWindowDays, ConversionEvents: p.ConversionEvents}); err != nil {
		t.Errorf("a decoded pixel audience the platform refuses: %v", err)
	}
	ids := make([]string, reddit.MaxEngagementCampaignIDs)
	for i := range ids {
		ids[i] = strconv.Itoa(i + 1)
	}
	p, err = decodeRedditRetargetingAudience(t, audienceBody(reddit.RetargetingTypeEngagement, map[string]any{
		"tracking_types": reddit.RetargetingTrackingTypes(), "campaign_ids": ids, "lookback_window_days": reddit.MaxEngagementLookbackDays}))
	if err != nil {
		t.Fatalf("every tracking type, 500 campaigns: %v", err)
	}
	if _, err := reddit.NormalizeRetargetingAudience(reddit.RetargetingAudience{Name: p.Name, Type: p.Type,
		LookbackWindowDays: p.LookbackWindowDays, TrackingTypes: p.TrackingTypes, CampaignIDs: p.CampaignIds}); err != nil {
		t.Errorf("a decoded engagement audience the platform refuses: %v", err)
	}
}

func TestRedditRetargetingAudienceDecoder_RefusesWhatThePlatformWould(t *testing.T) {
	tooMany := make([]string, reddit.MaxEngagementCampaignIDs+1)
	for i := range tooMany {
		tooMany[i] = strconv.Itoa(i + 1)
	}
	px, eng := reddit.RetargetingTypePixel, reddit.RetargetingTypeEngagement
	for name, body := range map[string]map[string]any{
		"no name":            {"type": px, "lookback_window_days": 30},
		"customer list":      audienceBody("CUSTOMER_LIST", nil),
		"lookback 0":         audienceBody(px, map[string]any{"lookback_window_days": 0}),
		"lookback 181":       audienceBody(eng, map[string]any{"lookback_window_days": 181}),
		"CUSTOM event":       audienceBody(px, map[string]any{"conversion_events": []string{"CUSTOM"}}),
		"unknown tracking":   audienceBody(eng, map[string]any{"tracking_types": []string{"SHARES"}}),
		"campaign id shape":  audienceBody(eng, map[string]any{"campaign_ids": []string{"1/2"}}),
		"too many campaigns": audienceBody(eng, map[string]any{"campaign_ids": tooMany}),
	} {
		if _, err := decodeRedditRetargetingAudience(t, body); err == nil {
			t.Errorf("%s: the decoder accepted %v", name, body)
		}
	}
}
