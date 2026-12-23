// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// A conversion event on leads is gated by META_WEBSITE_LEADS_ENABLED alone, one on conversions by
// META_CONVERSION_EVENT_ENABLED alone.
func TestMeta_PreflightCreate_WebsiteLeads(t *testing.T) {
	const websiteLeads = `{"metaConfig":{"objective":"Leads","pixelId":"4242","conversionEvent":"lead"}}`
	t.Run("off", func(t *testing.T) {
		t.Setenv(constants.EnvMetaWebsiteLeadsEnabled, "TRUE")
		t.Setenv(constants.EnvMetaConversionEventEnabled, "true")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "leads with a pixel", config: `{"metaConfig":{"objective":"leads","pixelId":"4242","conversionEvent":" "}}`},
			{name: "website leads", config: websiteLeads,
				want: "metaConfig.conversionEvent is disabled on this deployment (META_WEBSITE_LEADS_ENABLED is not \"true\")"},
			{name: "conversions", config: `{"metaConfig":{"objective":"conversions","conversionEvent":"LEAD"}}`},
		})
	})
	t.Run("on", func(t *testing.T) {
		t.Setenv(constants.EnvMetaWebsiteLeadsEnabled, "true")
		t.Setenv(constants.EnvMetaConversionEventEnabled, "false")
		t.Setenv(constants.EnvMetaLeadFormsEnabled, "true")
		t.Setenv(constants.EnvMetaCostCapEnabled, "true")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "website leads", config: websiteLeads},
			{name: "cost cap", config: `{"metaConfig":{"budget":50,"objective":"leads","pixelId":"4242","conversionEvent":"LEAD","costCap":10}}`},
			{name: "conversions still gated", config: `{"metaConfig":{"objective":"conversions","conversionEvent":"LEAD"}}`,
				want: "META_CONVERSION_EVENT_ENABLED is not \"true\""},
			{name: "no pixel", config: `{"metaConfig":{"objective":"leads","conversionEvent":"LEAD"}}`,
				want: "invalid campaign config: metaConfig.conversionEvent: needs pixelId on the leads objective"},
			{name: "a numeric pixel", config: `{"metaConfig":{"objective":"leads","pixelId":4242,"conversionEvent":"LEAD"}}`,
				want: "needs pixelId on the leads objective, the numeric string id"},
			{name: "a form too", config: `{"metaConfig":{"objective":"leads","pixelId":"4242","conversionEvent":"LEAD","leadFormId":"5550001"}}`,
				want: "metaConfig.conversionEvent: cannot be combined with leadFormId"},
			{name: "a purchase", config: `{"metaConfig":{"objective":"leads","pixelId":"4242","conversionEvent":"PURCHASE"}}`,
				want: `metaConfig.conversionEvent: "PURCHASE" is not one of LEAD`},
			{name: "manual bidding", config: `{"metaConfig":{"objective":"leads","pixelId":"4242","conversionEvent":"LEAD","bidding":{"strategy":"manual","bidAmount":1}}}`,
				want: "metaConfig.bidding: manual bidding is a cost-per-link-click bid cap, which a website leads campaign"},
		})
	})
}

// With the flag on, Dispatch creates the OUTCOME_LEADS campaign and records its event; off, it
// refuses before any request.
func TestMeta_DispatchCreatesWebsiteLeads(t *testing.T) {
	var (
		mu       sync.Mutex
		requests int
		bodies   = map[string]map[string]any{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests++
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode %s body: %v", r.URL.Path, err)
		}
		bodies[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]] = body
		_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
	}))
	defer srv.Close()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{},
		meta.WithBaseURL(srv.URL), meta.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }))
	cfg := json.RawMessage(`{"metaConfig":{"budget":100,"startDate":"2099-01-01","endDate":"2099-02-01","geoTargets":["US"],
		"objective":"leads","pixelId":"4242","conversionEvent":"lead","variants":[{"primaryText":"Join us","headline":"KubeCon"}]}}`)

	t.Setenv(constants.EnvMetaWebsiteLeadsEnabled, "false")
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg)
	var nuc interface{ NoUpstreamCreate() bool }
	if camp != nil || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() || !strings.Contains(err.Error(), constants.EnvMetaWebsiteLeadsEnabled) {
		t.Fatalf("Dispatch with the flag off = %+v, %v; want a NoUpstreamCreate refusal naming the flag", camp, err)
	}
	mu.Lock()
	sent := requests
	mu.Unlock()
	if sent != 0 {
		t.Fatalf("%d requests with the flag off, want none", sent)
	}

	t.Setenv(constants.EnvMetaWebsiteLeadsEnabled, "true")
	camp, err = d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	var result meta.CampaignResult
	if err := json.Unmarshal(camp.Result, &result); err != nil || result.ConversionEvent != "LEAD" {
		t.Errorf("result = %s, %v; want the event LEAD recorded", camp.Result, err)
	}
	mu.Lock()
	defer mu.Unlock()
	promoted, _ := bodies["adsets"]["promoted_object"].(map[string]any)
	if bodies["campaigns"]["objective"] != "OUTCOME_LEADS" || promoted["pixel_id"] != "4242" || promoted["custom_event_type"] != "LEAD" {
		t.Errorf("objective %v, promoted_object %v; want OUTCOME_LEADS with the pixel and LEAD", bodies["campaigns"]["objective"], promoted)
	}
}
