// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// marketServer answers the delivery estimate with status and body, and forwards the rest to a geoServer.
func marketServer(t *testing.T, lookup string, status int, body string) (*geoServer, string, func() []string) {
	t.Helper()
	gs := newGeoServer(t, lookup)
	var mu sync.Mutex
	var specs []string
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/delivery_estimate") {
			gs.Config.Handler.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		specs = append(specs, r.URL.Path+" "+r.URL.Query().Get("optimization_goal")+" "+r.URL.Query().Get("targeting_spec"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(func() { front.Close(); gs.Close() })
	return gs, front.URL, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), specs...) }
}

// TestCreateCampaign_GeoMarketsReachTheAdSet: with no geoTargets the metro areas are the whole
// targeting; one estimate of just those keys is read before the first write.
func TestCreateCampaign_GeoMarketsReachTheAdSet(t *testing.T) {
	gs, url, specs := marketServer(t, "", http.StatusOK, `{"data":[{"estimate_ready":true}]}`)
	in := metaFieldInput()
	in.GeoTargets = nil
	in.Targeting = &AudienceTargeting{GeoMarkets: []string{" comscore_market:2001", "COMSCORE_MARKET:2001", "COMSCORE_MARKET:2051"}}
	if _, err := biddingClient(url, 100).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if want := []string{`/act_777/delivery_estimate REACH {"geo_locations":{"geo_markets":[{"key":"COMSCORE_MARKET:2001"},{"key":"COMSCORE_MARKET:2051"}]}}`}; !reflect.DeepEqual(specs(), want) {
		t.Errorf("estimates = %v, want %v", specs(), want)
	}
	lookups, _, bodies := gs.snapshot()
	if len(lookups) != 0 {
		t.Errorf("lookups = %v, want none", lookups)
	}
	targeting, _ := bodies["adsets"]["targeting"].(map[string]any)
	want := map[string]any{"geo_markets": []any{map[string]any{"key": "COMSCORE_MARKET:2001"}, map[string]any{"key": "COMSCORE_MARKET:2051"}}}
	if !reflect.DeepEqual(targeting["geo_locations"], want) {
		t.Errorf("geo_locations = %#v, want %#v", targeting["geo_locations"], want)
	}
}

// TestCreateCampaign_GeoMarketRefusalsCreateNothing: an overlap is refused without an estimate, and a
// key Meta does not accept fails; neither sends a write.
func TestCreateCampaign_GeoMarketRefusalsCreateNothing(t *testing.T) {
	const usRegion = `{"data":{"regions":{"3847":{"key":"3847","type":"region","country_code":"US"}}}}`
	const ready = `{"data":[{"estimate_ready":true}]}`
	for _, tc := range []struct {
		name, lookup string
		countries    []string
		regions      []string
		excluded     []string
		status       int
		body, want   string
		refusal      bool
		estimates    int
	}{
		{"the US as a country", "", []string{"US"}, nil, nil, 200, ready, "could overlap", true, 0},
		{"a US region", usRegion, nil, []string{"3847"}, nil, 200, ready, "could overlap", true, 0},
		{"an excluded US region", usRegion, nil, nil, []string{"3847"}, 200, ready, "which metro area a place is in", true, 0},
		{"a key Meta refuses", "", []string{"CA"}, nil, nil, 400, `{"error":{"message":"Invalid parameter","code":100}}`, "could not be confirmed with Meta", false, 1},
		{"no estimate", "", nil, nil, nil, 200, `{"data":[]}`, "gave no estimate", false, 1},
		{"an empty estimate", "", nil, nil, nil, 200, `{"data":[{}]}`, "gave no estimate", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gs, url, specs := marketServer(t, tc.lookup, tc.status, tc.body)
			in := metaFieldInput()
			in.GeoTargets = tc.countries
			in.Targeting = &AudienceTargeting{GeoMarkets: []string{"COMSCORE_MARKET:2001"}, Regions: tc.regions, ExcludedRegions: tc.excluded}
			_, err := biddingClient(url, 100).CreateCampaign(context.Background(), in)
			var refusal *domain.PreflightRefusal
			if err == nil || !strings.Contains(err.Error(), tc.want) || errors.As(err, &refusal) != tc.refusal {
				t.Fatalf("err = %v, want %q (refusal %v)", err, tc.want, tc.refusal)
			}
			if _, posts, _ := gs.snapshot(); len(posts) != 0 || len(specs()) != tc.estimates {
				t.Errorf("posts = %v, estimates = %d; want none and %d", posts, len(specs()), tc.estimates)
			}
		})
	}
}

func TestNormalizeGeoMarkets(t *testing.T) {
	for _, bad := range []string{"", "2001", "DMA:501", "COMSCORE_MARKET:", "COMSCORE_MARKET:02001", "COMSCORE_MARKET:20x"} {
		if _, err := normalizeGeoMarkets([]string{bad}); !errors.Is(err, domain.ErrCreateConfigInvalid) {
			t.Errorf("%q: err = %v, want a config refusal", bad, err)
		}
	}
	var many []string
	for i := 1; i <= MaxGeoKeys+1; i++ {
		many = append(many, fmt.Sprintf("COMSCORE_MARKET:%d", i))
	}
	if _, err := normalizeGeoMarkets(many); err == nil || !strings.Contains(err.Error(), "at most 25") {
		t.Errorf("%d markets: err = %v, want the limit", len(many), err)
	}
	if err := CheckSpecialAdCategoryTargeting(&AudienceTargeting{GeoMarkets: many[:1]}); err == nil || !strings.Contains(err.Error(), "geoMarkets are not supported") {
		t.Errorf("special ad category: err = %v", err)
	}
}
