// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// TestCreateCampaign_AttributionSettingReachesTheConversionsAdSet: a setting is sent as the ad
// set's attribution_spec, click-through first and a 0 window left out; without one the ad set
// carries no such field (Meta's default).
func TestCreateCampaign_AttributionSettingReachesTheConversionsAdSet(t *testing.T) {
	click := func(d float64) map[string]any { return map[string]any{"event_type": "CLICK_THROUGH", "window_days": d} }
	view := map[string]any{"event_type": "VIEW_THROUGH", "window_days": float64(1)}
	engaged := map[string]any{"event_type": "ENGAGED_VIDEO_VIEW", "window_days": float64(1)}
	for _, tc := range []struct {
		name string
		attr *AttributionSetting
		want any
	}{
		{"none", nil, nil},
		{"1-day click", &AttributionSetting{ClickThroughDays: 1}, []any{click(1)}},
		{"7-day click, 1-day view", &AttributionSetting{ClickThroughDays: 7, ViewThroughDays: 1}, []any{click(7), view}},
		{"7-day click, 1-day view, 1-day engaged view", &AttributionSetting{ClickThroughDays: 7, ViewThroughDays: 1, EngagedViewDays: 1}, []any{click(7), view, engaged}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adsetCap := newBodyCapture()
			srv := metaFieldServer(t, adsetCap, newBodyCapture())
			defer srv.Close()
			in := metaFieldInput()
			in.Objective, in.PixelID, in.AttributionSetting = "conversions", "1234567890", tc.attr
			if _, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in); err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			got, has := adsetCap.get()["attribution_spec"]
			if (tc.want == nil) == has || (has && !reflect.DeepEqual(got, tc.want)) {
				t.Fatalf("attribution_spec = %#v (present %v), want %#v", got, has, tc.want)
			}
		})
	}
}

// TestCreateCampaign_AttributionSettingRefusalsSendNothing: a setting on any objective but
// conversions, or a window combination outside the allowed ones, is a config-invalid refusal with no
// request sent.
func TestCreateCampaign_AttributionSettingRefusalsSendNothing(t *testing.T) {
	for _, tc := range []struct {
		name, objective string
		attr            AttributionSetting
		want            string
	}{
		{"on traffic", "traffic", AttributionSetting{ClickThroughDays: 7}, `metaConfig.attributionSetting: applies only to the conversions objective, whose ad set optimizes for a pixel event (objective is "traffic")`},
		{"on the default objective", "", AttributionSetting{ClickThroughDays: 7}, `objective is "traffic"`},
		{"on leads", "leads", AttributionSetting{ClickThroughDays: 7}, `objective is "leads"`},
		{"on awareness", "awareness", AttributionSetting{ClickThroughDays: 7}, `objective is "awareness"`},
		{"missing click", "conversions", AttributionSetting{ViewThroughDays: 1}, "clickThroughDays 0 is not allowed; Meta accepts 1 or 7"},
		{"28-day click", "conversions", AttributionSetting{ClickThroughDays: 28}, "clickThroughDays 28 is not allowed"},
		{"7-day view", "conversions", AttributionSetting{ClickThroughDays: 7, ViewThroughDays: 7}, "viewThroughDays 7 is not allowed"},
		{"7-day engaged view", "conversions", AttributionSetting{ClickThroughDays: 7, ViewThroughDays: 1, EngagedViewDays: 7}, "engagedViewDays 7 is not allowed"},
		{"engaged view without view", "conversions", AttributionSetting{ClickThroughDays: 7, EngagedViewDays: 1}, "engagedViewDays 1 needs viewThroughDays 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("no request may be sent, got %s %s", r.Method, r.URL.String())
			}))
			defer srv.Close()
			in := metaFieldInput()
			a := tc.attr
			in.Objective, in.PixelID, in.AttributionSetting = tc.objective, "1234567890", &a
			res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
			var refusal *domain.PreflightRefusal
			if res != nil || !errors.As(err, &refusal) || !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCampaign = %+v, %v; want a config-invalid pre-flight refusal containing %q", res, err, tc.want)
			}
		})
	}
}
