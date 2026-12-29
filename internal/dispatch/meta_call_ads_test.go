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

func TestMeta_PreflightCreate_PhoneCall(t *testing.T) {
	const call = `{"metaConfig":{"objective":"leads","callPhoneNumber":"+14155550100"}}`
	t.Run("off", func(t *testing.T) {
		t.Setenv(constants.EnvMetaCallAdsEnabled, "TRUE")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "blank", config: `{"metaConfig":{"objective":"leads","callPhoneNumber":" "}}`},
			{name: "a number", config: call, want: "metaConfig.callPhoneNumber is disabled on this deployment (META_CALL_ADS_ENABLED is not \"true\")"},
		})
	})
	t.Run("on", func(t *testing.T) {
		for _, env := range []string{constants.EnvMetaCallAdsEnabled, constants.EnvMetaAdSetsEnabled, constants.EnvMetaDeviceTargetingEnabled} {
			t.Setenv(env, "true")
		}
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "a number", config: call},
			{name: "a JSON number", config: `{"metaConfig":{"objective":"leads","callPhoneNumber":14155550100}}`, want: "callPhoneNumber"},
			{name: "another country", config: `{"metaConfig":{"objective":"leads","callPhoneNumber":"+14155550100","geoTargets":["GB"]}}`,
				want: "metaConfig.callPhoneNumber: is not a phone number of the target country GB"},
			{name: "a desktop device", config: `{"metaConfig":{"objective":"leads","callPhoneNumber":"+14155550100","targeting":{"devicePlatforms":["desktop"]}}}`,
				want: "metaConfig.callPhoneNumber: works on phones only"},
			{name: "several ad sets", config: `{"metaConfig":{"objective":"leads","callPhoneNumber":"+14155550100","adSets":[{"name":"A","budget":50,"geoTargets":["US"]},{"name":"B","budget":50,"geoTargets":["US"]}]}}`,
				want: "metaConfig.callPhoneNumber: cannot be combined with adSets"},
			{name: "manual bidding", config: `{"metaConfig":{"objective":"leads","callPhoneNumber":"+14155550100","bidding":{"strategy":"manual","bidAmount":1}}}`,
				want: "which a phone call ad (callPhoneNumber) cannot carry"},
		})
	})
}

// The audience estimate has the create's gate and rules.
func TestMetaEstimateInput_PhoneCall(t *testing.T) {
	config := json.RawMessage(`{"metaConfig":{"objective":"leads","callPhoneNumber":"+14155550100"}}`)
	if _, err := metaEstimateInput(config); err == nil || !strings.Contains(err.Error(), constants.EnvMetaCallAdsEnabled) {
		t.Errorf("with the flag off: %v", err)
	}
	t.Setenv(constants.EnvMetaCallAdsEnabled, "true")
	if in, err := metaEstimateInput(config); err != nil || in.CallPhoneNumber != "+14155550100" {
		t.Errorf("metaEstimateInput = %+v, %v", in, err)
	}
}

func callRow() *model.Campaign {
	row := metaAddRow()
	row.ConfigSnapshot = []byte(`{"objective":"leads","callPhoneNumber":"+14155550100","variants":[{"Headline":"H"}]}`)
	row.Result = []byte(`{"AccountID":"act_777","CampaignID":"555","AdSetID":"888","CallPhoneNumber":"+14155550100"}`)
	return row
}

// A new ad on a phone call campaign calls the same number.
func TestMeta_AddMetaAd_PhoneCallCampaign(t *testing.T) {
	metaAddFlags(t)
	t.Setenv(constants.EnvMetaCallAdsEnabled, "true")
	api := &metaAddAPI{answers: map[string]metaAddAnswer{"GET /555": leadsCampaign}}
	if _, err := runMetaAdd(t, api, callRow(), metaAddBrief(), metaAdd(), nil); err != nil {
		t.Fatalf("AddMetaAd: %v", err)
	}
	if raw, _ := json.Marshal(api.body("POST /act_777/adcreatives")); !strings.Contains(string(raw), `"call_to_action":{"type":"CALL_NOW","value":{"link":"tel:+14155550100"}}`) {
		t.Errorf("creative = %s", raw)
	}
}

func TestMeta_AddMetaAd_PhoneCallRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		flag, result, want string
	}{
		"flag off":       {"false", string(callRow().Result), "a phone number, which needs META_CALL_ADS_ENABLED"},
		"another number": {"true", `{"AccountID":"act_777","AdSetID":"888","CallPhoneNumber":"+14155550199"}`, "do not name the same phone number"},
		"none recorded":  {"true", `{"AccountID":"act_777","AdSetID":"888"}`, "do not name the same phone number"},
	} {
		t.Run(name, func(t *testing.T) {
			metaAddFlags(t)
			t.Setenv(constants.EnvMetaCallAdsEnabled, tc.flag)
			row, api := callRow(), &metaAddAPI{}
			row.Result = []byte(tc.result)
			_, err := runMetaAdd(t, api, row, metaAddBrief(), metaAdd(), nil)
			if !errors.Is(err, domain.ErrMetaAdAddUnfit) || !strings.Contains(err.Error(), tc.want) || len(api.requests()) != 0 {
				t.Errorf("AddMetaAd = %v after %v; want a refusal saying %q before any request", err, api.requests(), tc.want)
			}
		})
	}
}

// A phone call campaign keeps its country; its other targeting can change.
func TestMeta_WriteTargeting_PhoneCallCampaign(t *testing.T) {
	for name, tc := range map[string]struct {
		change     model.MetaTargetingChange
		inSnapshot bool
		want       string
	}{
		"country":                              {model.MetaTargetingChange{Countries: []string{"CA"}}, false, "its locations cannot be changed here"},
		"region":                               {model.MetaTargetingChange{Regions: []string{"3847"}}, false, "its locations cannot be changed here"},
		"city":                                 {model.MetaTargetingChange{Cities: []string{"1"}}, false, "its locations cannot be changed here"},
		"country, number only in the snapshot": {model.MetaTargetingChange{Countries: []string{"CA"}}, true, "its locations cannot be changed here"},
		"adults":                               {model.MetaTargetingChange{AgeMin: metaAge30()}, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s, c := newMetaTargetingStub(t, metaTargetingAnswers{}), metaTargetingCampaign()
			blob := &c.Result
			if tc.inSnapshot {
				blob = &c.ConfigSnapshot
			}
			fields := map[string]any{}
			if err := json.Unmarshal(*blob, &fields); err != nil {
				t.Fatal(err)
			}
			fields[map[bool]string{false: "CallPhoneNumber", true: "callPhoneNumber"}[tc.inSnapshot]] = "+14155550100"
			*blob, _ = json.Marshal(fields)
			err := s.write(c, &tc.change)
			if tc.want == "" {
				if err != nil {
					t.Errorf("write = %v", err)
				}
				return
			}
			var r *rejectedTargetingError
			if !errors.As(err, &r) || !strings.Contains(r.reason, tc.want) || len(s.requests()) != 0 {
				t.Errorf("write = %v after %d requests; want a refusal saying %q", err, len(s.requests()), tc.want)
			}
		})
	}
}

// With the flag on, Dispatch creates the ad and records its number; off, it refuses before any request.
func TestMeta_DispatchCreatesPhoneCallAds(t *testing.T) {
	var mu sync.Mutex
	requests, bodies := 0, map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		requests++
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
			return
		}
		bodies[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]] = string(raw)
		_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
	}))
	defer srv.Close()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{},
		meta.WithBaseURL(srv.URL), meta.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }))
	cfg := json.RawMessage(`{"metaConfig":{"budget":100,"startDate":"2099-01-01","endDate":"2099-02-01","geoTargets":["US"],
		"objective":"leads","callPhoneNumber":"+14155550100","variants":[{"primaryText":"Join us","headline":"KubeCon"}]}}`)

	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg)
	var nuc interface{ NoUpstreamCreate() bool }
	if camp != nil || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() || !strings.Contains(err.Error(), constants.EnvMetaCallAdsEnabled) {
		t.Fatalf("Dispatch with the flag off = %+v, %v; want a NoUpstreamCreate refusal naming the flag", camp, err)
	}
	mu.Lock()
	sent := requests
	mu.Unlock()
	if sent != 0 {
		t.Fatalf("%d requests with the flag off, want none", sent)
	}

	t.Setenv(constants.EnvMetaCallAdsEnabled, "true")
	if camp, err = d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	var result meta.CampaignResult
	if err := json.Unmarshal(camp.Result, &result); err != nil || result.CallPhoneNumber != "+14155550100" {
		t.Errorf("result = %s, %v; want the number recorded", camp.Result, err)
	}
	if !strings.Contains(string(camp.ConfigSnapshot), `"callPhoneNumber":"+14155550100"`) {
		t.Errorf("snapshot = %s, want the number", camp.ConfigSnapshot)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(bodies["adsets"], `"destination_type":"PHONE_CALL"`) || !strings.Contains(bodies["adcreatives"], `"link":"tel:+14155550100"`) {
		t.Errorf("ad set = %s\ncreative = %s", bodies["adsets"], bodies["adcreatives"])
	}
}
