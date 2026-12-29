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

func TestMeta_PreflightCreate_MessageAd(t *testing.T) {
	const messenger = `{"metaConfig":{"objective":"engagement","messageApp":"messenger"}}`
	t.Run("off", func(t *testing.T) {
		t.Setenv(constants.EnvMetaMessageAdsEnabled, "TRUE")
		t.Setenv(constants.EnvMetaOptimizationGoalEnabled, "true")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "blank", config: `{"metaConfig":{"objective":"engagement","messageApp":" "}}`},
			{name: "an app", config: messenger, want: "metaConfig.messageApp is disabled on this deployment (META_MESSAGE_ADS_ENABLED is not \"true\")"},
			{name: "an app and a goal", config: `{"metaConfig":{"objective":"engagement","messageApp":"messenger","optimizationGoal":"LINK_CLICKS"}}`, want: "META_MESSAGE_ADS_ENABLED"},
		})
	})
	t.Run("on", func(t *testing.T) {
		t.Setenv(constants.EnvMetaMessageAdsEnabled, "true")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "an app", config: messenger},
			{name: "a goal, with no other flag", config: `{"metaConfig":{"objective":"engagement","messageApp":"messenger","optimizationGoal":"LINK_CLICKS"}}`},
			{name: "a number", config: `{"metaConfig":{"objective":"engagement","messageApp":7}}`, want: "messageApp"},
			{name: "traffic", config: `{"metaConfig":{"messageApp":"messenger"}}`, want: "metaConfig.messageApp: applies only to the engagement objective"},
			{name: "instagram without an account", config: `{"metaConfig":{"objective":"engagement","messageApp":"instagram"}}`, want: "needs instagramUserId"},
			{name: "instagram without an image", config: `{"metaConfig":{"objective":"engagement","messageApp":"instagram","instagramUserId":"178414","variants":[{"primaryText":"Join us","headline":"KubeCon"}]}}`,
				want: "metaConfig.variants[0]: needs an image or a video of its own"},
			{name: "manual bidding", config: `{"metaConfig":{"objective":"engagement","messageApp":"messenger","bidding":{"strategy":"manual","bidAmount":1}}}`,
				want: "needs the traffic or leads objective"},
		})
	})
}

// The audience estimate has the create's gate, but not the rules about the ads.
func TestMetaEstimateInput_MessageAd(t *testing.T) {
	config := json.RawMessage(`{"metaConfig":{"objective":"engagement","messageApp":"instagram"}}`)
	if _, err := metaEstimateInput(config); err == nil || !strings.Contains(err.Error(), constants.EnvMetaMessageAdsEnabled) {
		t.Errorf("with the flag off: %v", err)
	}
	t.Setenv(constants.EnvMetaMessageAdsEnabled, "true")
	if in, err := metaEstimateInput(config); err != nil || in.MessageApp != "instagram" {
		t.Errorf("metaEstimateInput = %+v, %v", in, err)
	}
}

func messageRow(app string) *model.Campaign {
	row := metaAddRow()
	row.ConfigSnapshot = []byte(`{"objective":"engagement","messageApp":"` + app + `","instagramUserId":"178414","variants":[{"Headline":"H"}]}`)
	row.Result = []byte(`{"AccountID":"act_777","CampaignID":"555","AdSetID":"888","MessageApp":"` + app + `"}`)
	return row
}

// A new ad on a message campaign opens the same app.
func TestMeta_AddMetaAd_MessageCampaign(t *testing.T) {
	metaAddFlags(t)
	t.Setenv(constants.EnvMetaMessageAdsEnabled, "true")
	api := &metaAddAPI{answers: map[string]metaAddAnswer{"GET /555": {body: `{"id":"555","status":"ACTIVE","account_id":"777","objective":"OUTCOME_ENGAGEMENT"}`}}}
	if _, err := runMetaAdd(t, api, messageRow("messenger"), metaAddBrief(), metaAdd(), nil); err != nil {
		t.Fatalf("AddMetaAd: %v", err)
	}
	if raw, _ := json.Marshal(api.body("POST /act_777/adcreatives")); !strings.Contains(string(raw), `"call_to_action":{"type":"MESSAGE_PAGE","value":{"app_destination":"MESSENGER"}}`) {
		t.Errorf("creative = %s", raw)
	}
}

func TestMeta_AddMetaAd_MessageRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		app, flag, result, want string
		is                      error
	}{
		"flag off":      {"messenger", "false", "", "a message app, which needs META_MESSAGE_ADS_ENABLED", domain.ErrMetaAdAddUnfit},
		"another app":   {"messenger", "true", `{"AccountID":"act_777","AdSetID":"888","MessageApp":"instagram"}`, "do not name the same message app", domain.ErrMetaAdAddUnfit},
		"none recorded": {"messenger", "true", `{"AccountID":"act_777","AdSetID":"888"}`, "do not name the same message app", domain.ErrMetaAdAddUnfit},
		"no image":      {"instagram", "true", "", "set image_asset_id or video_asset_id", domain.ErrMetaAdAddInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			metaAddFlags(t)
			t.Setenv(constants.EnvMetaMessageAdsEnabled, tc.flag)
			row, api := messageRow(tc.app), &metaAddAPI{}
			if tc.result != "" {
				row.Result = []byte(tc.result)
			}
			_, err := runMetaAdd(t, api, row, metaAddBrief(), metaAdd(func(a *model.MetaAdAdd) { a.ImageAssetID = "" }), nil)
			if !errors.Is(err, tc.is) || !strings.Contains(err.Error(), tc.want) || len(api.requests()) != 0 {
				t.Errorf("AddMetaAd = %v after %v; want a refusal saying %q before any request", err, api.requests(), tc.want)
			}
		})
	}
}

// With the flag on, Dispatch creates the ad and records its app; off, it refuses before any request.
func TestMeta_DispatchCreatesMessageAds(t *testing.T) {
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
		"objective":"engagement","messageApp":"messenger","variants":[{"primaryText":"Join us","headline":"KubeCon"}]}}`)

	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg)
	var nuc interface{ NoUpstreamCreate() bool }
	if camp != nil || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() || !strings.Contains(err.Error(), constants.EnvMetaMessageAdsEnabled) {
		t.Fatalf("Dispatch with the flag off = %+v, %v; want a NoUpstreamCreate refusal naming the flag", camp, err)
	}
	mu.Lock()
	sent := requests
	mu.Unlock()
	if sent != 0 {
		t.Fatalf("%d requests with the flag off, want none", sent)
	}

	t.Setenv(constants.EnvMetaMessageAdsEnabled, "true")
	if camp, err = d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	var result meta.CampaignResult
	if err := json.Unmarshal(camp.Result, &result); err != nil || result.MessageApp != "messenger" {
		t.Errorf("result = %s, %v; want the app recorded", camp.Result, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(bodies["adsets"], `"destination_type":"MESSENGER"`) || !strings.Contains(bodies["adcreatives"], `"type":"MESSAGE_PAGE"`) {
		t.Errorf("ad set = %s\ncreative = %s", bodies["adsets"], bodies["adcreatives"])
	}
}

// A replaced snapshot can keep the app and lose its Instagram account: the ad is refused before any request.
func TestMeta_AddMetaAd_InstagramChatNeedsTheAccount(t *testing.T) {
	metaAddFlags(t)
	t.Setenv(constants.EnvMetaMessageAdsEnabled, "true")
	row, api := messageRow("instagram"), &metaAddAPI{}
	row.ConfigSnapshot = []byte(`{"objective":"engagement","messageApp":"instagram","variants":[{"Headline":"H"}]}`)
	_, err := runMetaAdd(t, api, row, metaAddBrief(), metaAdd(func(a *model.MetaAdAdd) { a.ImageAssetID = "11111111-1111-4111-8111-111111111111" }), nil)
	if !errors.Is(err, domain.ErrMetaAdAddUnfit) || !strings.Contains(err.Error(), "needs instagramUserId") || len(api.requests()) != 0 {
		t.Errorf("AddMetaAd = %v after %v; want a refusal naming instagramUserId before any request", err, api.requests())
	}
}
