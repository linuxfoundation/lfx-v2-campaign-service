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

// TestMeta_PreflightCreate_ValueBidding: VALUE and minRoas have one flag of their own, and each
// combination Meta does not take is a synchronous 400.
func TestMeta_PreflightCreate_ValueBidding(t *testing.T) {
	cfg := func(s string) string {
		return `{"metaConfig":{"objective":"conversions","pixelId":"4242","budget":100,` + s + `}}`
	}
	t.Setenv(constants.EnvMetaCostCapEnabled, "true")
	t.Setenv(constants.EnvMetaCustomConversionEnabled, "true")
	t.Setenv(constants.EnvMetaConversionEventEnabled, "true")
	t.Run("off", func(t *testing.T) {
		t.Setenv(constants.EnvMetaMoreOptimizationGoalsEnabled, "true")
		t.Setenv(constants.EnvMetaValueBiddingEnabled, "yes")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "null", config: cfg(`"minRoas":null`)},
			{name: "own goal", config: cfg(`"optimizationGoal":"OFFSITE_CONVERSIONS"`)},
			{name: "value", config: cfg(`"optimizationGoal":"value"`),
				want: `metaConfig.optimizationGoal is disabled on this deployment (META_VALUE_BIDDING_ENABLED is not "true")`},
			{name: "floor", config: cfg(`"minRoas":2`),
				want: `metaConfig.minRoas is disabled on this deployment (META_VALUE_BIDDING_ENABLED is not "true")`},
		})
	})
	t.Run("on", func(t *testing.T) {
		t.Setenv(constants.EnvMetaMoreOptimizationGoalsEnabled, "false")
		t.Setenv(constants.EnvMetaValueBiddingEnabled, "true")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "value", config: cfg(`"optimizationGoal":"VALUE"`)},
			{name: "floor", config: cfg(`"optimizationGoal":"VALUE","minRoas":1.5`)},
			{name: "own goal has another flag", config: cfg(`"optimizationGoal":"OFFSITE_CONVERSIONS"`), want: "META_MORE_OPTIMIZATION_GOALS_ENABLED is not"},
			{name: "floor without value", config: cfg(`"minRoas":2`), want: "metaConfig.minRoas: needs optimizationGoal VALUE"},
			{name: "floor out of range", config: cfg(`"optimizationGoal":"VALUE","minRoas":0`), want: "from 0.01 to 1000"},
			{name: "a string floor, broken budget", config: `{"metaConfig":{"objective":"conversions","budget":"lots","optimizationGoal":"VALUE","minRoas":"2"}}`,
				want: `metaConfig: "minRoas" must be a number (a ratio of purchase value to spend)`},
			{name: "two case-variant keys", config: cfg(`"optimizationGoal":"VALUE","minRoas":2,"MinRoas":null`), want: "more than one minRoas key"},
			{name: "another event", config: cfg(`"optimizationGoal":"VALUE","conversionEvent":"LEAD"`), want: "needs the PURCHASE conversion event"},
			{name: "custom conversion", config: `{"metaConfig":{"objective":"conversions","customConversionId":"7788","optimizationGoal":"VALUE"}}`,
				want: "cannot be used with customConversionId"},
			{name: "cost cap", config: cfg(`"optimizationGoal":"VALUE","costCap":5`), want: "metaConfig.costCap: cannot be combined with optimizationGoal VALUE"},
			{name: "manual bid", config: cfg(`"optimizationGoal":"VALUE","bidding":{"strategy":"manual","bidAmount":1}`), want: "needs the traffic or leads objective"},
		})
	})
}

// TestMeta_DispatchCarriesMinROAS: on, the goal and the floor reach the ad set and the row records
// automatic bidding; off, Dispatch refuses before any write.
func TestMeta_DispatchCarriesMinROAS(t *testing.T) {
	t.Setenv(constants.EnvMetaValueBiddingEnabled, "true")
	var (
		mu     sync.Mutex
		adSet  map[string]any
		writes int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
			return
		}
		writes++
		if strings.HasSuffix(r.URL.Path, "/adsets") {
			if err := json.NewDecoder(r.Body).Decode(&adSet); err != nil {
				t.Errorf("decode ad set: %v", err)
			}
		}
		_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
	}))
	defer srv.Close()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{},
		meta.WithBaseURL(srv.URL), meta.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }))
	config := func(goal string) json.RawMessage {
		return json.RawMessage(`{"metaConfig":{"budget":100,"startDate":"2099-01-01","endDate":"2099-02-01","geoTargets":["US"],
			"objective":"conversions","pixelId":"4242",` + goal + `"minRoas":2.5,"variants":[{"primaryText":"Join us","headline":"KubeCon"}]}}`)
	}
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, config(`"optimizationGoal":"VALUE",`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if camp.BiddingStrategy == nil || *camp.BiddingStrategy != model.BiddingAutomatic || camp.MaxCPCBid != nil {
		t.Errorf("recorded bidding = %v, max CPC = %v; want automatic and none", camp.BiddingStrategy, camp.MaxCPCBid)
	}
	mu.Lock()
	if adSet["optimization_goal"] != "VALUE" || adSet["bid_strategy"] != "LOWEST_COST_WITH_MIN_ROAS" ||
		!reflect.DeepEqual(adSet["bid_constraints"], map[string]any{"roas_average_floor": float64(25000)}) {
		t.Errorf("ad set = %v", adSet)
	}
	writes = 0
	mu.Unlock()

	t.Setenv(constants.EnvMetaValueBiddingEnabled, "false")
	for _, goal := range []string{`"optimizationGoal":"VALUE",`, ""} {
		camp, err = d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, config(goal))
		var nuc interface{ NoUpstreamCreate() bool }
		if camp != nil || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() || !strings.Contains(err.Error(), constants.EnvMetaValueBiddingEnabled) {
			t.Fatalf("Dispatch with the flag off = %+v, %v; want a NoUpstreamCreate refusal naming the flag", camp, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if writes != 0 {
		t.Fatalf("%d writes with the flag off, want 0", writes)
	}
}
