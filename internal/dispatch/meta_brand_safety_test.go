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

// TestMeta_PreflightCreate_SpendCap: off, a cap is a 400 naming META_SPEND_CAP_ENABLED; on, a cap
// that is not positive is a 400; a wrong-typed one is refused on its type rather than read as
// absent, even beside an unrelated broken field.
func TestMeta_PreflightCreate_SpendCap(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		t.Setenv(constants.EnvMetaSpendCapEnabled, "yes")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "absent", config: `{"metaConfig":{"objective":"traffic"}}`},
			{name: "null", config: `{"metaConfig":{"spendCap":null}}`},
			{name: "cap", config: `{"metaConfig":{"spendCap":500}}`,
				want: "metaConfig.spendCap is disabled on this deployment (META_SPEND_CAP_ENABLED is not \"true\")"},
		})
	})
	t.Run("on", func(t *testing.T) {
		t.Setenv(constants.EnvMetaSpendCapEnabled, "true")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "positive", config: `{"metaConfig":{"spendCap":500}}`},
			{name: "zero", config: `{"metaConfig":{"spendCap":0}}`, want: "invalid campaign config: metaConfig.spendCap: must be a positive amount"},
			{name: "negative", config: `{"metaConfig":{"spendCap":-1}}`, want: "metaConfig.spendCap: must be a positive amount"},
			{name: "a string cap, broken budget", config: `{"metaConfig":{"budget":"lots","spendCap":"500"}}`,
				want: `invalid campaign config: metaConfig: "spendCap" must be a number`},
			{name: "two case-variant keys", config: `{"metaConfig":{"spendCap":500,"SpendCap":null}}`,
				want: `more than one spendCap key ("SpendCap", "spendCap")`},
		})
	})
}

// TestMeta_PreflightCreate_BrandSafety: off, a block is a 400 naming META_BRAND_SAFETY_ENABLED; on,
// NormalizeBrandSafety's rules are 400s and a wrong-typed block is refused on its type.
func TestMeta_PreflightCreate_BrandSafety(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		t.Setenv(constants.EnvMetaBrandSafetyEnabled, "")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "absent", config: `{"metaConfig":{}}`},
			{name: "block", config: `{"metaConfig":{"brandSafety":{"contentFilterLevels":["FEED_STRICT"]}}}`,
				want: "metaConfig.brandSafety is disabled on this deployment (META_BRAND_SAFETY_ENABLED is not \"true\")"},
		})
	})
	t.Run("on", func(t *testing.T) {
		t.Setenv(constants.EnvMetaBrandSafetyEnabled, "true")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "valid", config: `{"metaConfig":{"brandSafety":{"contentFilterLevels":["feed_strict","AN_RELAXED"],"excludedPublisherListIds":["111"]}}}`},
			{name: "unknown level", config: `{"metaConfig":{"brandSafety":{"contentFilterLevels":["FEED_LOOSE"]}}}`,
				want: `metaConfig.brandSafety.contentFilterLevels: "FEED_LOOSE" is not a Meta content filter level`},
			{name: "a string list", config: `{"metaConfig":{"budget":"lots","brandSafety":{"excludedPublisherListIds":"111"}}}`,
				want: `invalid campaign config: metaConfig: "brandSafety" must be an object of contentFilterLevels and excludedPublisherListIds (string lists)`},
		})
	})
}

// TestMeta_DispatchCarriesSpendCapAndBrandSafety: with both flags on, the spend cap reaches the
// campaign in cents and the brand-safety block the ad set's targeting; off, Dispatch refuses each
// before any request.
func TestMeta_DispatchCarriesSpendCapAndBrandSafety(t *testing.T) {
	t.Setenv(constants.EnvMetaSpendCapEnabled, "true")
	t.Setenv(constants.EnvMetaBrandSafetyEnabled, "true")
	var (
		mu              sync.Mutex
		campaign, adSet map[string]any
		writes          int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodGet {
			writes++
		}
		decode := func(into *map[string]any) {
			b, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(b, into); err != nil {
				t.Errorf("decode body: %v", err)
			}
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/publisher_block_lists"):
			_, _ = io.WriteString(w, `{"data":[{"id":"111","name":"Gambling sites"}]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			decode(&campaign)
			_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			decode(&adSet)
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
		"objective":"traffic","spendCap":1500,"brandSafety":{"contentFilterLevels":["FEED_STRICT"],"excludedPublisherListIds":["111"]},
		"variants":[{"primaryText":"Join us","headline":"KubeCon"}]}}`)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	mu.Lock()
	if got := campaign["spend_cap"]; got != float64(150000) {
		t.Errorf("campaign spend_cap = %#v, want 150000 (cents)", got)
	}
	targeting, _ := adSet["targeting"].(map[string]any)
	if got := targeting["brand_safety_content_filter_levels"]; !reflect.DeepEqual(got, []any{"FEED_STRICT"}) {
		t.Errorf("brand_safety_content_filter_levels = %#v", got)
	}
	if got := targeting["excluded_publisher_list_ids"]; !reflect.DeepEqual(got, []any{"111"}) {
		t.Errorf("excluded_publisher_list_ids = %#v", got)
	}
	writes = 0
	mu.Unlock()

	for _, env := range []string{constants.EnvMetaSpendCapEnabled, constants.EnvMetaBrandSafetyEnabled} {
		t.Setenv(env, "false")
		camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg)
		var nuc interface{ NoUpstreamCreate() bool }
		if camp != nil || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() || !strings.Contains(err.Error(), env) {
			t.Fatalf("Dispatch with %s off = %+v, %v; want a NoUpstreamCreate refusal naming the flag", env, camp, err)
		}
		t.Setenv(env, "true")
	}
	mu.Lock()
	defer mu.Unlock()
	if writes != 0 {
		t.Fatalf("%d writes with a flag off, want 0", writes)
	}
}
