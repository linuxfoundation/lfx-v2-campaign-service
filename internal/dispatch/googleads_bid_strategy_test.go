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

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// gBidStrategyDispatcher wires a dispatcher to a fake Google Ads API whose campaign row is row
// (merged into the campaign identity), and returns the campaigns:mutate bodies it received.
func gBidStrategyDispatcher(t *testing.T, row map[string]any, mutateStatus int) (*GoogleAdsDispatcher, func() []string) {
	t.Helper()
	var (
		mu      sync.Mutex
		mutates []string
	)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "campaigns:mutate") {
			mu.Lock()
			mutates = append(mutates, string(body))
			mu.Unlock()
			if mutateStatus != 0 {
				w.WriteHeader(mutateStatus)
				_, _ = io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"errors":[{"errorCode":{"biddingError":"BIDDING_STRATEGY_NOT_SUPPORTED"}}]}]}}`)
				return
			}
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaigns/777"}]}`)
			return
		}
		c := map[string]any{"resourceName": "customers/1234567890/campaigns/777", "id": "777"}
		for k, v := range row {
			c[k] = v
		}
		out, _ := json.Marshal(map[string]any{"campaign": c})
		_, _ = io.WriteString(w, `{"results":[`+string(out)+`]}`)
	}))
	t.Cleanup(apiSrv.Close)
	d := NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL),
	)
	return d, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), mutates...)
	}
}

func gBidStrategyCampaign() *model.Campaign {
	return &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: settingsProvenance()}
}

func searchManualRow() map[string]any {
	return map[string]any{"status": "ENABLED", "advertisingChannelType": "SEARCH", "biddingStrategyType": "MANUAL_CPC"}
}

func TestReadBidStrategy_MapsTargetAndAllowedSet(t *testing.T) {
	d, _ := gBidStrategyDispatcher(t, map[string]any{
		"status": "ENABLED", "advertisingChannelType": "DEMAND_GEN", "biddingStrategyType": "TARGET_CPA",
		"targetCpa": map[string]any{"targetCpaMicros": "25000000"},
	}, 0)
	got, err := d.ReadBidStrategy(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign())
	if err != nil {
		t.Fatalf("ReadBidStrategy: %v", err)
	}
	if got.Strategy != "target-cpa" || got.TargetCPA != 25 || got.GoogleType != "TARGET_CPA" {
		t.Fatalf("got %+v, want target-cpa 25", got)
	}
	if strings.Join(got.AllowedStrategies, ",") != "maximize-clicks,maximize-conversion-value,maximize-conversions,target-cpa" {
		t.Fatalf("allowed = %v, want Demand Gen's set", got.AllowedStrategies)
	}
}

func TestWriteBidStrategy_GateOffRefusesBeforeGoogle(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsBidStrategyUpdateEnabled, "")
	d, mutates := gBidStrategyDispatcher(t, searchManualRow(), 0)
	_, err := d.WriteBidStrategy(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), model.BidStrategyChange{Strategy: "maximize-clicks"})
	if !errors.Is(err, domain.ErrBidStrategyRejected) {
		t.Fatalf("err = %v, want ErrBidStrategyRejected", err)
	}
	if len(mutates()) != 0 {
		t.Fatal("a mutate was sent while the gate is off")
	}
}

func TestWriteBidStrategy_SwitchesWithOneMutate(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsBidStrategyUpdateEnabled, "true")
	d, mutates := gBidStrategyDispatcher(t, searchManualRow(), 0)
	got, err := d.WriteBidStrategy(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.BidStrategyChange{Strategy: "target-cpa", TargetCPA: 12.5})
	if err != nil {
		t.Fatalf("WriteBidStrategy: %v", err)
	}
	if got.Strategy != "target-cpa" || got.TargetCPA != 12.5 {
		t.Fatalf("got %+v", got)
	}
	m := mutates()
	if len(m) != 1 {
		t.Fatalf("mutates = %d, want 1", len(m))
	}
	if !strings.Contains(m[0], `"updateMask":"maximize_conversions.target_cpa_micros"`) ||
		!strings.Contains(m[0], `"maximizeConversions":{"targetCpaMicros":12500000}`) {
		t.Fatalf("mutate body = %s", m[0])
	}
}

func TestWriteBidStrategy_Refusals(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsBidStrategyUpdateEnabled, "true")
	adopted := gBidStrategyCampaign()
	adopted.Result = []byte(`{"customerId":"1234567890","adopted":true}`)
	cases := []struct {
		name     string
		row      map[string]any
		campaign *model.Campaign
		change   model.BidStrategyChange
		want     error
	}{
		{"adopted", searchManualRow(), adopted, model.BidStrategyChange{Strategy: "maximize-clicks"}, domain.ErrBidStrategyUnwritable},
		{"removed", map[string]any{"status": "REMOVED", "advertisingChannelType": "SEARCH", "biddingStrategyType": "MANUAL_CPC"}, nil, model.BidStrategyChange{Strategy: "maximize-clicks"}, domain.ErrBidStrategyUnwritable},
		{"portfolio", map[string]any{"status": "ENABLED", "advertisingChannelType": "SEARCH", "biddingStrategyType": "TARGET_SPEND", "biddingStrategy": "customers/1234567890/biddingStrategies/5"}, nil, model.BidStrategyChange{Strategy: "manual-cpc"}, domain.ErrBidStrategyUnwritable},
		{"strategy not on channel", map[string]any{"status": "ENABLED", "advertisingChannelType": "PERFORMANCE_MAX", "biddingStrategyType": "MAXIMIZE_CONVERSIONS"}, nil, model.BidStrategyChange{Strategy: "manual-cpc"}, domain.ErrBidStrategyRejected},
		{"target missing", searchManualRow(), nil, model.BidStrategyChange{Strategy: "target-roas"}, domain.ErrBidStrategyRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, mutates := gBidStrategyDispatcher(t, tc.row, 0)
			c := tc.campaign
			if c == nil {
				c = gBidStrategyCampaign()
			}
			_, err := d.WriteBidStrategy(context.Background(), "p1", model.ProviderGoogleAds, c, tc.change)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			var r interface{ BidStrategyRefusalReason() string }
			if !errors.As(err, &r) || r.BidStrategyRefusalReason() == "" {
				t.Fatalf("err = %v carries no refusal reason", err)
			}
			if len(mutates()) != 0 {
				t.Fatal("a mutate was sent for a refused change")
			}
		})
	}
}

func TestWriteBidStrategy_AlreadySetWritesNothing(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsBidStrategyUpdateEnabled, "true")
	d, mutates := gBidStrategyDispatcher(t, searchManualRow(), 0)
	if _, err := d.WriteBidStrategy(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), model.BidStrategyChange{Strategy: "manual-cpc"}); err != nil {
		t.Fatalf("WriteBidStrategy: %v", err)
	}
	if len(mutates()) != 0 {
		t.Fatal("a mutate was sent for a campaign already on the strategy")
	}
}

func TestWriteBidStrategy_GoogleRefusalIsRejected(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsBidStrategyUpdateEnabled, "true")
	d, _ := gBidStrategyDispatcher(t, searchManualRow(), http.StatusBadRequest)
	_, err := d.WriteBidStrategy(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), model.BidStrategyChange{Strategy: "maximize-clicks"})
	if !errors.Is(err, domain.ErrBidStrategyRejected) {
		t.Fatalf("err = %v, want ErrBidStrategyRejected", err)
	}
}

func TestWriteBidStrategy_AccountGuardsSendNothing(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsBidStrategyUpdateEnabled, "true")
	other := gBidStrategyCampaign()
	other.Result = []byte(`{"customerId":"9999999999"}`)
	unknown := gBidStrategyCampaign()
	unknown.Result = []byte(`{}`)
	for name, c := range map[string]*model.Campaign{"another customer": other, "no recorded customer": unknown} {
		t.Run(name, func(t *testing.T) {
			d, mutates := gBidStrategyDispatcher(t, searchManualRow(), 0)
			_, err := d.WriteBidStrategy(context.Background(), "p1", model.ProviderGoogleAds, c, model.BidStrategyChange{Strategy: "maximize-clicks"})
			if !errors.Is(err, domain.ErrCampaignAccountMismatch) {
				t.Fatalf("err = %v, want ErrCampaignAccountMismatch", err)
			}
			if len(mutates()) != 0 {
				t.Fatal("a mutate was sent")
			}
		})
	}
}

// maximize-conversions with a target CPA is the state Google reports as MAXIMIZE_CONVERSIONS with that target, which the
// read names target-cpa: a repeat is answered without a write, and in the read's vocabulary.
func TestWriteBidStrategy_FoldedTargetMatchesWithoutWrite(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsBidStrategyUpdateEnabled, "true")
	d, mutates := gBidStrategyDispatcher(t, map[string]any{
		"status": "ENABLED", "advertisingChannelType": "SEARCH", "biddingStrategyType": "MAXIMIZE_CONVERSIONS",
		"maximizeConversions": map[string]any{"targetCpaMicros": "20000000"},
	}, 0)
	got, err := d.WriteBidStrategy(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.BidStrategyChange{Strategy: "maximize-conversions", TargetCPA: 20})
	if err != nil {
		t.Fatalf("WriteBidStrategy: %v", err)
	}
	if got.Strategy != "target-cpa" || len(mutates()) != 0 {
		t.Fatalf("strategy = %q, mutates = %d; want target-cpa and none", got.Strategy, len(mutates()))
	}
}

func TestWriteBidStrategy_UnusableAcknowledgementIsUnconfirmed(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsBidStrategyUpdateEnabled, "true")
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "campaigns:mutate") {
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaigns/888"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"results":[{"campaign":{"resourceName":"customers/1234567890/campaigns/777","id":"777","status":"ENABLED","advertisingChannelType":"SEARCH","biddingStrategyType":"MANUAL_CPC"}}]}`)
	}))
	t.Cleanup(apiSrv.Close)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL))
	_, err := d.WriteBidStrategy(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), model.BidStrategyChange{Strategy: "maximize-clicks"})
	var u interface{ Unconfirmed() bool }
	if !errors.As(err, &u) || !u.Unconfirmed() {
		t.Fatalf("err = %v, want unconfirmed (acknowledged for another campaign)", err)
	}
}
