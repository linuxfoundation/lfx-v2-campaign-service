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

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// TestMeta_PreflightCreate_AdvantageCreative (#831): off, advantageCreative true is a 400 naming
// META_ADVANTAGE_CREATIVE_ENABLED and false is accepted; on, both are accepted; a non-boolean is a
// 400 on its type either way, so it is never read as false (OPT_OUT).
func TestMeta_PreflightCreate_AdvantageCreative(t *testing.T) {
	typeCases := []biddingPreflightCase{
		{name: "absent", config: `{"metaConfig":{"geoTargets":["US"]}}`},
		{name: "false", config: `{"metaConfig":{"advantageCreative":false}}`},
		{name: "null", config: `{"metaConfig":{"advantageCreative":null}}`},
		{name: "a string", config: `{"metaConfig":{"advantageCreative":"true"}}`, want: `"advantageCreative" must be a boolean`},
		{name: "a number, case-variant key", config: `{"metaConfig":{"AdvantageCreative":1}}`, want: `"AdvantageCreative" must be a boolean`},
	}
	for _, v := range []string{"", "TRUE", "1"} {
		t.Run("flag="+v, func(t *testing.T) {
			t.Setenv(constants.EnvMetaAdvantageCreativeEnabled, v)
			runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, append(typeCases, biddingPreflightCase{
				name: "true", config: `{"metaConfig":{"advantageCreative":true}}`,
				want: "metaConfig.advantageCreative is disabled on this deployment (META_ADVANTAGE_CREATIVE_ENABLED is not \"true\")",
			}))
		})
	}
	t.Run("flag=true", func(t *testing.T) {
		t.Setenv(constants.EnvMetaAdvantageCreativeEnabled, "true")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, append(typeCases, biddingPreflightCase{
			name: "true", config: `{"metaConfig":{"advantageCreative":true}}`,
		}))
	})
}

// advantageCreativeServer stubs a single-image create and records every creative body.
func advantageCreativeServer(t *testing.T) (*httptest.Server, func() []map[string]any) {
	var (
		mu        sync.Mutex
		creatives []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			_, _ = io.WriteString(w, `{"id":"120200000000456"}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			var m map[string]any
			b, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(b, &m); err != nil {
				t.Errorf("decode creative body: %v", err)
			}
			creatives = append(creatives, m)
			_, _ = io.WriteString(w, `{"id":"creative_1"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad_1"}`)
		default:
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}))
	return srv, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), creatives...)
	}
}

// TestMeta_DispatchSendsCreativeEnrollment (#831), through Dispatch to a stub Meta: flag off, the
// creative carries neither degrees_of_freedom_spec nor contextual_multi_ads (unchanged); flag on, it
// carries every feature OPT_OUT by default, OPT_IN with advantageCreative true, and
// multi-advertiser ads OPT_OUT either way.
func TestMeta_DispatchSendsCreativeEnrollment(t *testing.T) {
	for _, tc := range []struct {
		name, flag, extra, wantFeature, wantMulti string
	}{
		{"flag off", "false", ``, "", ""},
		{"flag on, default", "true", ``, meta.EnrollOptOut, meta.EnrollOptOut},
		{"flag on, explicit false", "true", `"advantageCreative":false,`, meta.EnrollOptOut, meta.EnrollOptOut},
		{"flag on, opted in", "true", `"advantageCreative":true,`, meta.EnrollOptIn, meta.EnrollOptOut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvMetaAdvantageCreativeEnabled, tc.flag)
			srv, creatives := advantageCreativeServer(t)
			defer srv.Close()
			d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{},
				meta.WithBaseURL(srv.URL), meta.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }))
			cfg := json.RawMessage(`{"metaConfig":{"budget":100,"startDate":"2099-01-01","endDate":"2099-02-01","geoTargets":["US"],` +
				tc.extra + `"variants":[{"primaryText":"Join us","headline":"KubeCon"}]}}`)
			if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			got := creatives()
			if len(got) != 1 {
				t.Fatalf("%d creatives, want 1", len(got))
			}
			multi, _ := got[0]["contextual_multi_ads"].(map[string]any)
			if s, _ := multi["enroll_status"].(string); s != tc.wantMulti {
				t.Fatalf("contextual_multi_ads = %v, want enroll_status %q", got[0]["contextual_multi_ads"], tc.wantMulti)
			}
			dof, hasDOF := got[0]["degrees_of_freedom_spec"].(map[string]any)
			if hasDOF != (tc.wantFeature != "") {
				t.Fatalf("degrees_of_freedom_spec = %v, want present %v", got[0]["degrees_of_freedom_spec"], tc.wantFeature != "")
			}
			if !hasDOF {
				return
			}
			spec, _ := dof["creative_features_spec"].(map[string]any)
			if len(spec) == 0 {
				t.Fatalf("creative_features_spec is empty: %v", dof)
			}
			for f, v := range spec {
				if m, _ := v.(map[string]any); m["enroll_status"] != tc.wantFeature {
					t.Fatalf("%s = %v, want enroll_status %s", f, v, tc.wantFeature)
				}
			}
		})
	}
}

// TestMeta_DispatchRefusesAdvantageCreativeWhileFlagIsOff: a path that skipped the pre-check is
// refused pre-create with the claim released, and Meta is never called.
func TestMeta_DispatchRefusesAdvantageCreativeWhileFlagIsOff(t *testing.T) {
	t.Setenv(constants.EnvMetaAdvantageCreativeEnabled, "false")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Meta request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{},
		meta.WithBaseURL(srv.URL), meta.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }))
	cfg := json.RawMessage(`{"metaConfig":{"budget":100,"startDate":"2099-01-01","endDate":"2099-02-01","geoTargets":["US"],` +
		`"advantageCreative":true,"variants":[{"primaryText":"Join us","headline":"KubeCon"}]}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg)
	var nuc interface{ NoUpstreamCreate() bool }
	if camp != nil || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() || !errors.Is(err, domain.ErrCreateConfigInvalid) ||
		!strings.Contains(err.Error(), constants.EnvMetaAdvantageCreativeEnabled) {
		t.Fatalf("Dispatch = %+v, %v; want a NoUpstreamCreate refusal naming %s", camp, err, constants.EnvMetaAdvantageCreativeEnabled)
	}
}
