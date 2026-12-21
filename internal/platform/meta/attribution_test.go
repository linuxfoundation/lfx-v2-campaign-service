// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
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

// TestCreateCampaign_AttributionSettingOnAReusedAdSetWarns: a create that adopts an ad set a prior
// attempt left sends no ad set write, so the requested window is not applied, and a step says so.
func TestCreateCampaign_AttributionSettingOnAReusedAdSetWarns(t *testing.T) {
	var mu sync.Mutex
	adSetPosts := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"id":"120100000000012"}`
		switch {
		case req.Method == http.MethodGet && strings.Contains(req.URL.RawQuery, "filtering") && strings.HasSuffix(req.URL.Path, "/campaigns"):
			body = `{"data":[{"id":"120200000000123","status":"PAUSED","objective":"OUTCOME_SALES"}]}`
		case req.Method == http.MethodGet && strings.Contains(req.URL.RawQuery, "filtering") && strings.HasSuffix(req.URL.Path, "/adsets"):
			body = `{"data":[{"id":"120300000000456","status":"PAUSED"}],"paging":{}}`
		case req.Method == http.MethodGet:
			body = `{"name":"x"}`
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/adsets"):
			mu.Lock()
			adSetPosts++
			mu.Unlock()
		case strings.HasSuffix(req.URL.Path, "/adcreatives"):
			body = `{"id":"creative_1"}`
		case strings.HasSuffix(req.URL.Path, "/ads"):
			body = `{"id":"ad_1"}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
		Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31", Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
		Objective: "conversions", PixelID: "1234567890", AttributionSetting: &AttributionSetting{ClickThroughDays: 7},
		ReconcileByName: true,
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	mu.Lock()
	posts := adSetPosts
	mu.Unlock()
	if res.AdSetID != "120300000000456" || posts != 0 {
		t.Fatalf("ad set = %q with %d ad set POSTs; want the reused 120300000000456 and none", res.AdSetID, posts)
	}
	if !anyStepContains(res.Steps, "attribution setting NOT applied to reused ad set 120300000000456") {
		t.Fatalf("steps = %v; want the attribution warning", res.Steps)
	}
}
