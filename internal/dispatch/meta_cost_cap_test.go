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

// TestMeta_PreflightCreate_CostCap: off, a cost cap is a 400 naming META_COST_CAP_ENABLED; on, each
// combination Meta does not take is a 400, and a wrong-typed cap is refused on its type.
func TestMeta_PreflightCreate_CostCap(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		t.Setenv(constants.EnvMetaCostCapEnabled, "yes")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "absent", config: `{"metaConfig":{"objective":"traffic"}}`},
			{name: "null", config: `{"metaConfig":{"costCap":null}}`},
			{name: "cap", config: `{"metaConfig":{"costCap":5}}`,
				want: "metaConfig.costCap is disabled on this deployment (META_COST_CAP_ENABLED is not \"true\")"},
		})
	})
	t.Run("on", func(t *testing.T) {
		t.Setenv(constants.EnvMetaCostCapEnabled, "true")
		t.Setenv(constants.EnvMetaAdScheduleEnabled, "true")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "valid", config: `{"metaConfig":{"budget":100,"objective":"traffic","costCap":5}}`},
			{name: "automatic bidding", config: `{"metaConfig":{"budget":100,"costCap":5,"bidding":{"strategy":"automatic"}}}`},
			{name: "manual bidding", config: `{"metaConfig":{"budget":100,"objective":"traffic","costCap":5,"bidding":{"strategy":"manual","bidAmount":1}}}`,
				want: "metaConfig.costCap: cannot be combined with manual bidding"},
			{name: "awareness", config: `{"metaConfig":{"objective":"awareness","costCap":5}}`,
				want: "metaConfig.costCap: is not available for the awareness objective"},
			{name: "ad schedule", config: `{"metaConfig":{"budget":100,"lifetimeBudget":true,"costCap":5,"adSchedule":{"days":[1],"startMinute":540,"endMinute":1020}}}`,
				want: "metaConfig.costCap: cannot be combined with adSchedule"},
			{name: "above the budget", config: `{"metaConfig":{"budget":4,"costCap":5}}`, want: "metaConfig.costCap: 5 is not below the budget 4"},
			{name: "a string cap, broken budget", config: `{"metaConfig":{"budget":"lots","costCap":"5"}}`,
				want: `invalid campaign config: metaConfig: "costCap" must be a number`},
			{name: "two case-variant keys", config: `{"metaConfig":{"costCap":5,"CostCap":null}}`,
				want: `more than one costCap key ("CostCap", "costCap")`},
		})
	})
}

// TestMeta_DispatchCarriesCostCap: on, the cap reaches the ad set in cents and the row records
// automatic bidding with no max CPC; off, Dispatch refuses it before any write.
func TestMeta_DispatchCarriesCostCap(t *testing.T) {
	t.Setenv(constants.EnvMetaCostCapEnabled, "true")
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
	cfg := json.RawMessage(`{"metaConfig":{"budget":100,"startDate":"2099-01-01","endDate":"2099-02-01","geoTargets":["US"],
		"objective":"traffic","costCap":2.5,"variants":[{"primaryText":"Join us","headline":"KubeCon"}]}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if camp.BiddingStrategy == nil || *camp.BiddingStrategy != model.BiddingAutomatic || camp.MaxCPCBid != nil {
		t.Errorf("recorded bidding = %v, max CPC = %v; want automatic and none", camp.BiddingStrategy, camp.MaxCPCBid)
	}
	mu.Lock()
	if adSet["bid_strategy"] != "COST_CAP" || adSet["bid_amount"] != float64(250) {
		t.Errorf("ad set bid_strategy=%v bid_amount=%v, want COST_CAP and 250", adSet["bid_strategy"], adSet["bid_amount"])
	}
	writes = 0
	mu.Unlock()

	t.Setenv(constants.EnvMetaCostCapEnabled, "false")
	camp, err = d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg)
	var nuc interface{ NoUpstreamCreate() bool }
	if camp != nil || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() || !strings.Contains(err.Error(), constants.EnvMetaCostCapEnabled) {
		t.Fatalf("Dispatch with the flag off = %+v, %v; want a NoUpstreamCreate refusal naming the flag", camp, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if writes != 0 {
		t.Fatalf("%d writes with the flag off, want 0", writes)
	}
}
