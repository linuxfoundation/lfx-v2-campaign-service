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
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// TestMeta_PreflightCreate_AttributionSetting: off, the setting is a 400 naming
// META_ATTRIBUTION_SETTING_ENABLED; on, the conversions-only rule and the window combinations are
// 400s; a wrong-typed setting is refused on its type rather than read as absent.
func TestMeta_PreflightCreate_AttributionSetting(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		t.Setenv(constants.EnvMetaAttributionSettingEnabled, "TRUE")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "absent", config: `{"metaConfig":{"objective":"conversions","pixelId":"1234567890"}}`},
			{name: "null", config: `{"metaConfig":{"objective":"conversions","pixelId":"1234567890","attributionSetting":null}}`},
			{name: "setting", config: `{"metaConfig":{"objective":"conversions","pixelId":"1234567890","attributionSetting":{"clickThroughDays":7}}}`,
				want: "metaConfig.attributionSetting is disabled on this deployment (META_ATTRIBUTION_SETTING_ENABLED is not \"true\")"},
		})
	})
	t.Run("on", func(t *testing.T) {
		t.Setenv(constants.EnvMetaAttributionSettingEnabled, "true")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "conversions", config: `{"metaConfig":{"objective":"Conversions","pixelId":"1234567890","attributionSetting":{"clickThroughDays":7,"viewThroughDays":1,"engagedViewDays":1}}}`},
			{name: "traffic", config: `{"metaConfig":{"attributionSetting":{"clickThroughDays":7}}}`,
				want: `invalid campaign config: metaConfig.attributionSetting: applies only to the conversions objective`},
			{name: "engaged view without view", config: `{"metaConfig":{"objective":"conversions","pixelId":"1234567890","attributionSetting":{"clickThroughDays":1,"engagedViewDays":1}}}`,
				want: "engagedViewDays 1 needs viewThroughDays 1"},
			{name: "a string setting", config: `{"metaConfig":{"objective":"conversions","pixelId":"1234567890","attributionSetting":"7d_click"}}`,
				want: `invalid campaign config: metaConfig: "attributionSetting" must be an object of clickThroughDays, viewThroughDays and engagedViewDays (integers)`},
		})
	})
}

// TestMeta_DispatchCarriesTheAttributionSetting: with the flag on the window reaches the conversions
// ad set as attribution_spec; off, Dispatch refuses it before any request.
func TestMeta_DispatchCarriesTheAttributionSetting(t *testing.T) {
	t.Setenv(constants.EnvMetaAttributionSettingEnabled, "true")
	var (
		mu       sync.Mutex
		requests int
		adSet    map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		requests++
		switch {
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			b, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(b, &adSet); err != nil {
				t.Errorf("decode ad set body: %v", err)
			}
			_, _ = io.WriteString(w, `{"id":"120200000000456"}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			_, _ = io.WriteString(w, `{"id":"creative_1"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad_1"}`)
		default:
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{},
		meta.WithBaseURL(srv.URL), meta.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }))
	cfg := json.RawMessage(`{"metaConfig":{"budget":100,"startDate":"2099-01-01","endDate":"2099-02-01","geoTargets":["US"],
		"objective":"conversions","pixelId":"1234567890","attributionSetting":{"clickThroughDays":7,"viewThroughDays":1},
		"variants":[{"primaryText":"Join us","headline":"KubeCon"}]}}`)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	mu.Lock()
	spec := adSet["attribution_spec"]
	mu.Unlock()
	want := []any{
		map[string]any{"event_type": "CLICK_THROUGH", "window_days": float64(7)},
		map[string]any{"event_type": "VIEW_THROUGH", "window_days": float64(1)},
	}
	if !reflect.DeepEqual(spec, want) {
		t.Fatalf("attribution_spec = %#v, want %#v", spec, want)
	}

	t.Setenv(constants.EnvMetaAttributionSettingEnabled, "false")
	mu.Lock()
	requests = 0
	mu.Unlock()
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg)
	var nuc interface{ NoUpstreamCreate() bool }
	if camp != nil || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() || !strings.Contains(err.Error(), constants.EnvMetaAttributionSettingEnabled) {
		t.Fatalf("Dispatch with the flag off = %+v, %v; want a NoUpstreamCreate refusal naming the flag", camp, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 0 {
		t.Fatalf("%d requests with the flag off, want none", requests)
	}
}
