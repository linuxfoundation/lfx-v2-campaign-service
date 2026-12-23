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

func TestMeta_PreflightCreate_AdvantagePlacements(t *testing.T) {
	t.Setenv(constants.EnvMetaAdvantagePlacementsEnabled, "yes")
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "off, false", config: `{"metaConfig":{"advantagePlacements":false,"placements":{"Reels":true}}}`},
		{name: "off, true", config: `{"metaConfig":{"advantagePlacements":true}}`,
			want: "metaConfig.advantagePlacements is disabled on this deployment (META_ADVANTAGE_PLACEMENTS_ENABLED is not \"true\")"},
	})
	t.Setenv(constants.EnvMetaAdvantagePlacementsEnabled, "true")
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "on, true", config: `{"metaConfig":{"advantagePlacements":true,"placements":{}}}`},
		{name: "on, a string", config: `{"metaConfig":{"advantagePlacements":"true"}}`, want: `"advantagePlacements" must be a boolean`},
		{name: "on, a chosen placement", config: `{"metaConfig":{"advantagePlacements":true,"placements":{"Reels":false}}}`,
			want: "metaConfig.advantagePlacements: Meta chooses the placements"},
	})
}

// Through Dispatch: opted in, the ad set carries no placement field and the snapshot records the
// choice; without it the ad set and the snapshot are as before; with the flag off nothing is sent.
func TestMeta_DispatchAdvantagePlacements(t *testing.T) {
	for _, tc := range []struct {
		name, flag, extra string
		wantPlatforms     bool
		wantRefused       bool
	}{
		{"opted in", "true", `"advantagePlacements":true,`, false, false},
		{"absent", "true", ``, true, false},
		{"flag off", "false", `"advantagePlacements":true,`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvMetaAdvantagePlacementsEnabled, tc.flag)
			var (
				mu       sync.Mutex
				adSet    map[string]any
				requests int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				requests++
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet:
					_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
				case strings.HasSuffix(r.URL.Path, "/adsets"):
					b, _ := io.ReadAll(r.Body)
					if err := json.Unmarshal(b, &adSet); err != nil {
						t.Errorf("decode body: %v", err)
					}
					_, _ = io.WriteString(w, `{"id":"120200000000456"}`)
				default:
					_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
				}
			}))
			defer srv.Close()
			d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{},
				meta.WithBaseURL(srv.URL), meta.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }))
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, json.RawMessage(
				`{"metaConfig":{"budget":100,"startDate":"2099-01-01","endDate":"2099-02-01","geoTargets":["US"],`+tc.extra+
					`"variants":[{"primaryText":"Join us","headline":"KubeCon"}]}}`))
			mu.Lock()
			defer mu.Unlock()
			if tc.wantRefused {
				var nuc interface{ NoUpstreamCreate() bool }
				if camp != nil || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() || requests != 0 {
					t.Fatalf("Dispatch = %+v, %v after %d requests; want a NoUpstreamCreate refusal and none", camp, err, requests)
				}
				return
			}
			if err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			targeting, _ := adSet["targeting"].(map[string]any)
			if targeting["geo_locations"] == nil {
				t.Fatalf("ad set targeting = %v", targeting)
			}
			for _, f := range []string{"publisher_platforms", "facebook_positions", "instagram_positions"} {
				if _, sent := targeting[f]; sent != tc.wantPlatforms {
					t.Errorf("%s sent = %v, want %v", f, sent, tc.wantPlatforms)
				}
			}
			if recorded := strings.Contains(string(camp.ConfigSnapshot), "dvantagePlacements"); recorded == tc.wantPlatforms {
				t.Errorf("snapshot = %s", camp.ConfigSnapshot)
			}
		})
	}
}
