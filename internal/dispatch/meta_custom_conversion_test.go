// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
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

// META_CUSTOM_CONVERSION_ENABLED alone decides, and every refusal is synchronous.
func TestMeta_PreflightCreate_CustomConversion(t *testing.T) {
	config := func(fields string) string {
		return `{"metaConfig":{"budget":50,"customConversionId":"7788",` + fields + `}}`
	}
	for _, v := range []string{"", "false", "TRUE", " true"} {
		t.Run("off "+v, func(t *testing.T) {
			t.Setenv(constants.EnvMetaCustomConversionEnabled, v)
			t.Setenv(constants.EnvMetaWebsiteLeadsEnabled, "true")
			t.Setenv(constants.EnvMetaConversionEventEnabled, "true")
			const want = "metaConfig.customConversionId is disabled on this deployment (META_CUSTOM_CONVERSION_ENABLED is not \"true\")"
			runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
				{name: "conversions", config: config(`"objective":"conversions"`), want: want},
				{name: "leads", config: config(`"objective":"leads"`), want: want},
				{name: "traffic", config: config(`"objective":"traffic"`), want: want},
				{name: "blank", config: `{"metaConfig":{"objective":"leads","customConversionId":" "}}`},
				{name: "null", config: `{"metaConfig":{"objective":"leads","customConversionId":null}}`},
			})
		})
	}
	t.Run("on", func(t *testing.T) {
		for _, env := range []string{constants.EnvMetaCustomConversionEnabled, constants.EnvMetaLeadFormsEnabled, constants.EnvMetaCostCapEnabled, constants.EnvMetaBoostPostEnabled} {
			t.Setenv(env, "true")
		}
		t.Setenv(constants.EnvMetaWebsiteLeadsEnabled, "false")
		t.Setenv(constants.EnvMetaConversionEventEnabled, "false")
		const manual = `,"bidding":{"strategy":"manual","bidAmount":1}`
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "conversions", config: config(`"objective":"Conversions"`)},
			{name: "leads", config: config(`"objective":" leads "`)},
			{name: "cost cap", config: config(`"objective":"leads","costCap":10`)},
			{name: "traffic", config: config(`"objective":"traffic"`), want: "metaConfig.customConversionId: applies only to the conversions and leads objectives"},
			{name: "malformed", config: `{"metaConfig":{"objective":"leads","customConversionId":"CC1"}}`, want: "is not a Meta custom conversion id"},
			{name: "a number", config: `{"metaConfig":{"objective":"leads","customConversionId":7788}}`, want: `"customConversionId" must be a string`},
			{name: "pixel", config: config(`"objective":"conversions","pixelId":"4242"`), want: "cannot be combined with pixelId"},
			{name: "numeric pixel", config: config(`"objective":"conversions","pixelId":4242`), want: `"pixelId" must be a string`},
			{name: "null pixel", config: config(`"objective":"conversions","pixelId":null`)},
			{name: "numeric form", config: config(`"objective":"leads","leadFormId":5550001`), want: `"leadFormId" must be a string`},
			{name: "numeric pixel without a custom conversion", config: `{"metaConfig":{"budget":50,"objective":"traffic","customConversionId":" ","pixelId":4242}}`},
			{name: "event", config: config(`"objective":"leads","conversionEvent":"LEAD"`), want: "cannot be combined with conversionEvent"},
			{name: "form", config: config(`"objective":"leads","leadFormId":"5550001"`), want: "cannot be combined with leadFormId"},
			{name: "manual bidding on leads", config: config(`"objective":"leads"` + manual), want: "which a website leads campaign (objective leads with conversionEvent or customConversionId) cannot carry"},
			{name: "manual bidding on conversions", config: config(`"objective":"conversions"` + manual), want: "metaConfig.bidding: manual bidding"},
			{name: "boost", config: config(`"objective":"leads",` + metaBoostFields), want: "metaConfig.customConversionId: a boost does not optimize"},
			{name: "boost on traffic", config: config(metaBoostFields), want: "metaConfig.customConversionId: applies only to"},
			{name: "event without a custom conversion still gated", config: `{"metaConfig":{"objective":"leads","pixelId":"4242","conversionEvent":"LEAD"}}`,
				want: "META_WEBSITE_LEADS_ENABLED is not \"true\""},
		})
	})
}

// Dispatch creates the campaign, and stores the id in the result and the snapshot; with the flag off it
// sends nothing. The estimate asks with the create's promoted object. A config without the field stores
// neither key.
func TestMeta_DispatchCreatesForACustomConversion(t *testing.T) {
	var (
		mu       sync.Mutex
		requests int
		bodies   = map[string]string{}
		promoted string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests++
		switch {
		case strings.HasSuffix(r.URL.Path, "/delivery_estimate"):
			promoted = r.URL.Query().Get("promoted_object")
			_, _ = io.WriteString(w, `{"data":[{"estimate_ready":true,"estimate_mau_lower_bound":1200,"estimate_mau_upper_bound":1400}]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
		default:
			raw, _ := io.ReadAll(r.Body)
			bodies[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]] = string(raw)
			_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
		}
	}))
	defer srv.Close()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{},
		meta.WithBaseURL(srv.URL), meta.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }))
	config := func(fields string) json.RawMessage {
		return json.RawMessage(`{"metaConfig":{"budget":100,"startDate":"2099-01-01","endDate":"2099-02-01","geoTargets":["US"],` + fields +
			`,"variants":[{"primaryText":"Join us","headline":"KubeCon"}]}}`)
	}
	sent := func() (int, string, string, string) {
		mu.Lock()
		defer mu.Unlock()
		return requests, bodies["campaigns"], bodies["adsets"], promoted
	}
	const object = `{"custom_conversion_id":"7788"}`
	for objective, odax := range map[string]string{"conversions": "OUTCOME_SALES", "leads": "OUTCOME_LEADS"} {
		cfg := config(`"objective":"` + objective + `","customConversionId":"7788"`)
		t.Setenv(constants.EnvMetaCustomConversionEnabled, "false")
		before, _, _, _ := sent()
		if camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg); camp != nil || !isNoUpstreamCreate(err) ||
			!strings.Contains(err.Error(), constants.EnvMetaCustomConversionEnabled) {
			t.Fatalf("Dispatch with the flag off = %+v, %v; want a NoUpstreamCreate refusal naming the flag", camp, err)
		}
		if _, called, err := d.EstimateMetaAudience(context.Background(), "cncf", model.ProviderMetaAds, cfg); err == nil || called {
			t.Fatalf("flag off: estimate called=%v, %v; want a refusal", called, err)
		}
		if after, _, _, _ := sent(); after != before {
			t.Fatalf("%d requests with the flag off, want none", after-before)
		}

		t.Setenv(constants.EnvMetaCustomConversionEnabled, "true")
		camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg)
		if err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		var result meta.CampaignResult
		if err := json.Unmarshal(camp.Result, &result); err != nil || result.CustomConversionID != "7788" || result.ConversionEvent != "" {
			t.Errorf("result = %s, %v; want only the custom conversion recorded", camp.Result, err)
		}
		if snap := decodeSnapshot[metaConfig](t, camp.ConfigSnapshot); snap.CustomConversionID != "7788" {
			t.Errorf("snapshot = %s, want the custom conversion", camp.ConfigSnapshot)
		}
		if _, campaign, adSet, _ := sent(); !strings.Contains(campaign, `"objective":"`+odax+`"`) || !strings.Contains(adSet, `"promoted_object":`+object) {
			t.Errorf("campaign %s\nad set %s\nwant %s with %s", campaign, adSet, odax, object)
		}
		if _, _, err := d.EstimateMetaAudience(context.Background(), "cncf", model.ProviderMetaAds, cfg); err != nil {
			t.Errorf("EstimateMetaAudience: %v", err)
		}
		if _, _, _, got := sent(); got != object {
			t.Errorf("estimate promoted_object = %s, want %s", got, object)
		}
	}

	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, config(`"objective":"conversions","pixelId":"4242"`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if stored := strings.ToLower(string(camp.ConfigSnapshot) + string(camp.Result)); strings.Contains(stored, "customconversionid") {
		t.Errorf("a config without the field stored %s", stored)
	}
}

const customConversionInsights = `{"data":[{"impressions":"1000","clicks":"40","spend":"25.00","reach":"400","frequency":"2.5",` +
	`"actions":[{"action_type":"offsite_conversion.custom.7788","value":"7"},{"action_type":"offsite_conversion.custom.77","value":"9"},` +
	`{"action_type":"offsite_conversion.fb_pixel_custom","value":"11"},{"action_type":"offsite_conversion.fb_pixel_lead","value":"12"},` +
	`{"action_type":"onsite_conversion.lead_grouped","value":"13"}]}]}`

// The recorded custom conversion alone is counted, and the extended read reports no on-Facebook leads
// for it. A malformed stored id counts nothing, even beside an event.
func TestMeta_ReadMetrics_CustomConversion(t *testing.T) {
	for name, tc := range map[string]struct {
		flag, result string
		want         float64 // -1: unavailable
	}{
		"counted":              {"true", `{"CustomConversionID":"7788"}`, 7},
		"counts over an event": {"true", `{"CustomConversionID":"7788","ConversionEvent":"LEAD"}`, 7},
		"not listed":           {"true", `{"CustomConversionID":"99"}`, -1},
		"flag off":             {"TRUE", `{"CustomConversionID":"7788"}`, -1},
		"not recorded":         {"true", `{}`, -1},
		"malformed":            {"true", `{"CustomConversionID":"7788 ","ConversionEvent":"LEAD"}`, -1},
		"another type":         {"true", `{"CustomConversionID":7788,"ConversionEvent":"LEAD"}`, -1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(constants.EnvMetaConversionsMetricsEnabled, tc.flag)
			t.Setenv(constants.EnvMetaExtendedMetricsEnabled, "true")
			d, _ := metaInsightsServer(t, customConversionInsights)
			// The snapshot can be replaced, so it does not decide.
			camp := &model.Campaign{PlatformCampaignID: "777", Result: []byte(tc.result), ConfigSnapshot: []byte(`{"customConversionId":"77"}`)}
			m, err := d.ReadMetrics(context.Background(), "proj", model.ProviderMetaAds, camp, model.MetricsWindowLast30Days)
			if err != nil {
				t.Fatalf("ReadMetrics: %v", err)
			}
			got := -1.0
			if m.Conversions != nil {
				got = *m.Conversions
			}
			wantStatus := model.ConversionsReported
			if tc.want < 0 {
				wantStatus = model.ConversionsUnavailable
			}
			if got != tc.want || m.ConversionsStatus != wantStatus || m.Leads != nil {
				t.Errorf("conversions = %v %q, leads = %v; want %v %q and no leads", got, m.ConversionsStatus, m.Leads, tc.want, wantStatus)
			}
		})
	}
}

// A new ad goes to a campaign whose snapshot and result name the same custom conversion, whatever the
// create flag says now.
func TestMeta_AddMetaAd_CustomConversionCampaign(t *testing.T) {
	metaAddFlags(t)
	for objective, odax := range map[string]string{"leads": "OUTCOME_LEADS", "conversions": "OUTCOME_SALES"} {
		row := metaAddRow()
		row.ConfigSnapshot = []byte(`{"objective":"` + objective + `","customConversionId":"7788","variants":[{"Headline":"H"}]}`)
		row.Result = []byte(`{"AccountID":"act_777","CampaignID":"555","AdSetID":"888","CustomConversionID":"7788"}`)
		api := &metaAddAPI{answers: map[string]metaAddAnswer{"GET /555": {body: `{"id":"555","status":"ACTIVE","account_id":"777","objective":"` + odax + `"}`}}}
		if _, err := runMetaAdd(t, api, row, metaAddBrief(), metaAdd(), nil); err != nil {
			t.Fatalf("%s: AddMetaAd: %v", objective, err)
		}
		if raw, _ := json.Marshal(api.body("POST /act_777/adcreatives")); !strings.Contains(string(raw), `"value":{"link":"https://events.example.org/register`) {
			t.Errorf("%s: creative = %s, want the event page on its button", objective, raw)
		}
	}
}
