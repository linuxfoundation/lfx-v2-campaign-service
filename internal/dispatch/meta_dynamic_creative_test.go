// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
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

const (
	dynamicAssetID    = "11111111-1111-4111-8111-111111111111"
	dynamicConversion = `"objective":"conversions","pixelId":"4242"`
	dynamicBlock      = `"dynamicCreative":{"images":[{"imageAssetId":"` + dynamicAssetID + `"},{"imageUrl":"https://cdn.example.org/b.png?sig=s3cret"}],` +
		`"primaryTexts":["Join us","See you there"],"headlines":["KubeCon"],"descriptions":["Cloud native"]}`
	dynamicVariant = `"variants":[{"primaryText":"P","headline":"H"}]`
)

// metaDynamicAPI answers a create and keeps the last body sent to each edge.
type metaDynamicAPI struct {
	mu       sync.Mutex
	bodies   map[string]string
	requests int
	refuseAd bool
}

func (a *metaDynamicAPI) start(t *testing.T, asset *model.CreativeAsset) *MetaDispatcher {
	t.Helper()
	a.bodies = map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.requests++
		w.Header().Set("Content-Type", "application/json")
		edge := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		switch {
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
			return
		case edge == "adimages":
			_, _ = io.WriteString(w, `{"images":{"creative":{"hash":"abc"}}}`)
		case edge == "ads" && a.refuseAd:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"no","code":100}}`)
		default:
			_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
		}
		a.bodies[edge] = string(raw)
	}))
	t.Cleanup(srv.Close)
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(srv.URL),
		meta.WithClock(func() time.Time { return time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC) }))
	d.SetCreativeAssetRepo(&fakeCreativeAssets{asset: asset})
	return d
}

func (a *metaDynamicAPI) sent() (map[string]string, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return maps.Clone(a.bodies), a.requests
}

func storedPNG() *model.CreativeAsset {
	return &model.CreativeAsset{ID: dynamicAssetID, MimeType: "image/png", Bytes: []byte("png")}
}

// TestMeta_PreflightCreate_DynamicCreative: everything it cannot be sent with, and every wrong shape, is a
// synchronous 400.
func TestMeta_PreflightCreate_DynamicCreative(t *testing.T) {
	for _, env := range []string{constants.EnvMetaDynamicCreativeEnabled, constants.EnvMetaBoostPostEnabled, constants.EnvMetaCarouselEnabled,
		constants.EnvMetaLeadFormsEnabled, constants.EnvMetaWebsiteLeadsEnabled, constants.EnvMetaCustomConversionEnabled,
		constants.EnvMetaAdvantageCreativeEnabled, constants.EnvMetaOptimizationGoalEnabled, constants.EnvMetaVideoEnabled} {
		t.Setenv(env, "true")
	}
	with := func(extra string) string { return metaBoostConfig(dynamicBlock + extra) }
	block := func(images, texts string) string {
		return metaBoostConfig(dynamicConversion + `,"dynamicCreative":{"images":` + images + `,"primaryTexts":` + texts + `,"headlines":["H"]}`)
	}
	const image = `[{"imageUrl":"https://cdn.example.org/a.png"}]`
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "conversions", config: with("," + dynamicConversion)},
		{name: "website leads", config: with(`,"objective":"leads","pixelId":"4242","conversionEvent":"LEAD"`)},
		{name: "website leads, custom conversion", config: with(`,"objective":"leads","customConversionId":"77"`)},
		{name: "single and empty variants", config: with("," + dynamicConversion + `,"format":"single","variants":[]`)},
		{name: "null", config: metaBoostConfig(`"dynamicCreative":null,` + dynamicVariant)},
		{name: "default objective", config: with(""), want: "metaConfig.dynamicCreative: needs the conversions objective"},
		{name: "plain leads", config: with(`,"objective":"leads"`), want: "metaConfig.dynamicCreative: needs the conversions objective"},
		{name: "variants", config: with("," + dynamicConversion + "," + dynamicVariant), want: "metaConfig.dynamicCreative: cannot be combined with variants"},
		{name: "video", config: with("," + dynamicConversion + `,"variants":[{"videoAssetId":"` + dynamicAssetID + `"}]`), want: "cannot be combined with variants"},
		{name: "wrong-typed variants", config: with("," + dynamicConversion + `,"variants":{"a":1}`), want: `"variants" must be a list`},
		{name: "carousel", config: with("," + dynamicConversion + `,"format":"carousel"`), want: "metaConfig.dynamicCreative: makes one single-image ad"},
		{name: "boost", config: with(`,"objective":"awareness",` + metaBoostFields), want: "metaConfig.dynamicCreative: makes one single-image ad"},
		{name: "boostPost", config: with("," + dynamicConversion + `,"boostPost":"987654321_555"`), want: "metaConfig.dynamicCreative: cannot be combined with boostPost"},
		{name: "lead form", config: with(`,"objective":"leads","leadFormId":"123"`), want: "metaConfig.dynamicCreative: cannot be combined with leadFormId"},
		{name: "advantage creative", config: with("," + dynamicConversion + `,"advantageCreative":true`), want: "metaConfig.dynamicCreative: cannot be combined with advantageCreative"},
		{name: "optimization goal", config: with(`,"objective":"traffic","optimizationGoal":"LINK_CLICKS"`), want: "metaConfig.dynamicCreative"},
		{name: "a list", config: metaBoostConfig(dynamicConversion + `,"dynamicCreative":[]`), want: "dynamicCreative"},
		{name: "true", config: metaBoostConfig(dynamicConversion + `,"dynamicCreative":true,` + dynamicVariant), want: "dynamicCreative"},
		{name: "empty", config: metaBoostConfig(dynamicConversion + `,"dynamicCreative":{}`), want: ".images: needs 1 to 10"},
		{name: "two spellings", config: with("," + dynamicConversion + `,"DynamicCreative":null`), want: "dynamicCreative"},
		{name: "images as strings", config: block(`["https://cdn.example.org/a.png"]`, `["P"]`), want: "dynamicCreative"},
		{name: "numeric asset", config: block(`[{"imageAssetId":7}]`, `["P"]`), want: "dynamicCreative"},
		{name: "malformed asset", config: block(`[{"imageAssetId":"7"}]`, `["P"]`), want: ".images[0].imageAssetId"},
		{name: "numeric text", config: block(image, `[7]`), want: "dynamicCreative"},
		{name: "null text", config: block(image, `[null]`), want: ".primaryTexts[0]: is blank"},
		{name: "one text", config: block(image, `"P"`), want: "dynamicCreative"},
		{name: "repeated text", config: block(image, `["P"," P"]`), want: ".primaryTexts[1]: is the same text"},
	})
}

// TestMeta_DynamicCreativeRefusedWhileTheFlagIsOff: only the exact value "true" turns it on; otherwise the
// 400 names the flag and Dispatch sends nothing.
func TestMeta_DynamicCreativeRefusedWhileTheFlagIsOff(t *testing.T) {
	cfg := json.RawMessage(metaBoostConfig(dynamicConversion + "," + dynamicBlock))
	for _, v := range []string{"", "false", "TRUE", "1", " true"} {
		t.Setenv(constants.EnvMetaDynamicCreativeEnabled, v)
		api := &metaDynamicAPI{}
		d := api.start(t, storedPNG())
		err := d.PreflightCreate(context.Background(), "cncf", model.ProviderMetaAds, cfg)
		if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), constants.EnvMetaDynamicCreativeEnabled) {
			t.Errorf("flag %q: PreflightCreate = %v, want a 400 naming the flag", v, err)
		}
		if camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg); camp != nil || !isNoUpstreamCreate(err) {
			t.Errorf("flag %q: Dispatch = %+v, %v; want nothing created", v, camp, err)
		}
		if _, n := api.sent(); n != 0 {
			t.Errorf("flag %q: %d requests, want none", v, n)
		}
	}
}

// TestMeta_DynamicCreativeDispatch: the stored image goes through the brief's asset resolver and the
// upload, one ad is the full count, and the campaign records the option with the signed URL redacted.
func TestMeta_DynamicCreativeDispatch(t *testing.T) {
	t.Setenv(constants.EnvMetaDynamicCreativeEnabled, "true")
	api := &metaDynamicAPI{}
	camp, err := api.start(t, storedPNG()).Dispatch(context.Background(), testBrief(), model.ProviderMetaAds,
		json.RawMessage(metaBoostConfig(dynamicConversion+","+dynamicBlock)))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if camp.Status != campaignStatusCreated || !strings.Contains(string(camp.Result), `"DynamicCreative":true`) || !metaIsDynamicCreative(camp) {
		t.Errorf("status = %q, result = %s", camp.Status, camp.Result)
	}
	snap := string(camp.ConfigSnapshot)
	if strings.Contains(snap, "s3cret") || !strings.Contains(snap, `"imageAssetId":"`+dynamicAssetID+`"`) || !strings.Contains(snap, `"primaryTexts":["Join us","See you there"]`) {
		t.Errorf("snapshot = %s", snap)
	}
	sent, _ := api.sent()
	if !strings.Contains(sent["adsets"], `"is_dynamic_creative":true`) ||
		!strings.Contains(sent["adcreatives"], `"images":[{"hash":"abc"},{"url":"https://cdn.example.org/b.png?sig=s3cret"}]`) {
		t.Errorf("sent = %v", sent)
	}
}

// TestMeta_DynamicCreativeWithoutItsAdIsDegraded: one ad was asked for, so none is not a complete create.
func TestMeta_DynamicCreativeWithoutItsAdIsDegraded(t *testing.T) {
	t.Setenv(constants.EnvMetaDynamicCreativeEnabled, "true")
	api := &metaDynamicAPI{refuseAd: true}
	camp, err := api.start(t, storedPNG()).Dispatch(context.Background(), testBrief(), model.ProviderMetaAds,
		json.RawMessage(metaBoostConfig(dynamicConversion+","+dynamicBlock)))
	if err != nil || camp.Status != campaignStatusCreatedDegraded || !metaIsDynamicCreative(camp) {
		t.Errorf("Dispatch = %+v, %v; want %s", camp, err, campaignStatusCreatedDegraded)
	}
}

// TestMeta_DynamicCreativeAssetRefusals: a stored asset that is not the brief's, or not an image, creates
// nothing.
func TestMeta_DynamicCreativeAssetRefusals(t *testing.T) {
	t.Setenv(constants.EnvMetaDynamicCreativeEnabled, "true")
	for want, asset := range map[string]*model.CreativeAsset{
		"meta dynamic creative image 1 references creative asset " + dynamicAssetID + ", which does not exist for this brief": nil,
		"not an image": {ID: dynamicAssetID, MimeType: "video/mp4", Bytes: []byte("mp4")},
	} {
		api := &metaDynamicAPI{}
		camp, err := api.start(t, asset).Dispatch(context.Background(), testBrief(), model.ProviderMetaAds,
			json.RawMessage(metaBoostConfig(dynamicConversion+","+dynamicBlock)))
		if camp != nil || !isNoUpstreamCreate(err) || !strings.Contains(err.Error(), want) {
			t.Errorf("Dispatch = %+v, %v; want %q", camp, err, want)
		}
		if sent, _ := api.sent(); len(sent) != 0 {
			t.Errorf("sent = %v, want nothing", sent)
		}
	}
}

// TestMeta_NoDynamicCreativeChangesNothing: absent or null, with the flag on or off, a create sends the
// same bodies and records nothing new.
func TestMeta_NoDynamicCreativeChangesNothing(t *testing.T) {
	run := func(flag, fields string) (map[string]string, *model.Campaign) {
		t.Setenv(constants.EnvMetaDynamicCreativeEnabled, flag)
		api := &metaDynamicAPI{}
		camp, err := api.start(t, nil).Dispatch(context.Background(), testBrief(), model.ProviderMetaAds,
			json.RawMessage(metaBoostConfig(dynamicConversion+","+fields)))
		if err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		sent, _ := api.sent()
		return sent, camp
	}
	want, _ := run("", dynamicVariant)
	for _, flag := range []string{"", "true"} {
		got, camp := run(flag, `"dynamicCreative":null,`+dynamicVariant)
		if !maps.Equal(got, want) || len(got) != 4 {
			t.Errorf("flag %q: sent %v\nwant %v", flag, got, want)
		}
		if text := string(camp.Result) + string(camp.ConfigSnapshot); strings.Contains(strings.ToLower(text), "dynamic") || metaIsDynamicCreative(camp) {
			t.Errorf("flag %q: recorded %s", flag, text)
		}
	}
}

// TestMeta_AddMetaAd_RefusesADynamicCreative: adding and replacing are refused by the snapshot or, when
// that was replaced, the result.
func TestMeta_AddMetaAd_RefusesADynamicCreative(t *testing.T) {
	metaAddFlags(t)
	bySnapshot, byResult := metaAddRow(), metaAddRow()
	bySnapshot.ConfigSnapshot = []byte(`{` + dynamicBlock + `}`)
	byResult.Result = []byte(`{"AccountID":"act_777","CampaignID":"555","AdSetID":"888","DynamicCreative":true}`)
	replace := metaAdd()
	replace.ReplacesAdID, replace.Activate = "999", true
	for name, row := range map[string]*model.Campaign{"snapshot": bySnapshot, "result": byResult} {
		for _, add := range []model.MetaAdAdd{metaAdd(), replace} {
			_, err := runMetaAdd(t, &metaAddAPI{}, row, metaAddBrief(), add, nil)
			if !errors.Is(err, domain.ErrMetaAdAddUnfit) || !strings.Contains(err.Error(), "dynamic creative campaign") {
				t.Errorf("%s: AddMetaAd = %v", name, err)
			}
		}
	}
}

// TestMeta_EstimateAudienceOfADynamicCreative: the estimate reads the ad set's audience, which the option
// does not change, whatever the flag is.
func TestMeta_EstimateAudienceOfADynamicCreative(t *testing.T) {
	var mu sync.Mutex
	var urls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		urls = append(urls, r.Method+" "+r.URL.String())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"estimate_ready":true,"estimate_mau_lower_bound":1200,"estimate_mau_upper_bound":1400}]}`)
	}))
	defer srv.Close()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(srv.URL))
	for _, fields := range []string{dynamicVariant, dynamicBlock} {
		res, _, err := d.EstimateMetaAudience(context.Background(), "cncf", model.ProviderMetaAds, json.RawMessage(metaBoostConfig(dynamicConversion+","+fields)))
		if err != nil || res.Status != "available" {
			t.Fatalf("EstimateMetaAudience = %+v, %v", res, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(urls) != 2 || urls[0] != urls[1] {
		t.Errorf("requests = %v, want the same one twice", urls)
	}
}
