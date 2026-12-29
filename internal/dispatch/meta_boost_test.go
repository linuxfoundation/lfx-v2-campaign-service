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

const metaBoostFields = `"format":"boost","boostPost":"987654321_555"`

func metaBoostConfig(fields string) string {
	return `{"metaConfig":{"budget":100,"startDate":"2026-08-01","endDate":"2026-08-31","geoTargets":["US"],` + fields + `}}`
}

// metaBoostAPI answers a boost create on the connection's Page; adStatus is the answer to POST /ads.
type metaBoostAPI struct {
	mu       sync.Mutex
	reqs     []string
	creative map[string]any
	adStatus int
}

func (a *metaBoostAPI) start(t *testing.T, page string) *MetaDispatcher {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		last := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		a.reqs = append(a.reqs, r.Method+" "+last)
		w.Header().Set("Content-Type", "application/json")
		answer := map[string]string{
			"GET act_777":           `{"name":"LF Core","account_status":1,"currency":"USD"}`,
			"GET 18000000000000555": `{"id":"18000000000000555","owner":{"id":"17840000000000001"},"media_product_type":"FEED","boost_eligibility_info":{"eligible_to_boost":true}}`,
			"GET 987654321_555":     `{"id":"987654321_555","from":{"id":"987654321"},"is_published":true,"is_inline_created":false,"is_expired":false,"is_eligible_for_promotion":true}`,
			"POST campaigns":        `{"id":"120100000000123"}`,
			"POST adsets":           `{"id":"120200000000456"}`,
			"POST adcreatives":      `{"id":"120300000000789"}`,
			"GET 120300000000789":   `{"id":"120300000000789","object_story_id":"987654321_555","source_instagram_media_id":"18000000000000555"}`,
			"POST ads":              `{"id":"120400000000321"}`,
		}[r.Method+" "+last]
		if answer == "" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if last == "adcreatives" {
			if err := json.NewDecoder(r.Body).Decode(&a.creative); err != nil {
				t.Errorf("decode creative: %v", err)
			}
		}
		if last == "ads" && a.adStatus != 0 {
			w.WriteHeader(a.adStatus)
			answer = `{"error":{"message":"no","code":100}}`
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	conn := activeMetaConn(goodMetaCreds)
	conn.ProviderConfig = map[string]string{"page_id": page}
	return NewMetaDispatcher(fakeConnReader{conn: conn}, identityEncryptor{}, meta.WithBaseURL(srv.URL),
		meta.WithClock(func() time.Time { return time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC) }))
}

func (a *metaBoostAPI) requests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.reqs...)
}

// TestMeta_PreflightCreate_Boost: what a boost needs and what it cannot carry is a synchronous 400.
func TestMeta_PreflightCreate_Boost(t *testing.T) {
	for _, env := range []string{constants.EnvMetaBoostPostEnabled, constants.EnvMetaCallToActionEnabled, constants.EnvMetaLeadFormsEnabled,
		constants.EnvMetaConversionEventEnabled, constants.EnvMetaAdvantageCreativeEnabled} {
		t.Setenv(env, "true")
	}
	with := func(extra string) string { return metaBoostConfig(metaBoostFields + extra) }
	const variant = `"variants":[{"primaryText":"P","headline":"H"}]`
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "boost", config: with("")},
		{name: "case and empty variants", config: metaBoostConfig(`"format":" BOOST ","boostPost":"987654321_555","variants":[]`)},
		{name: "engagement", config: with(`,"objective":"engagement"`)},
		{name: "awareness", config: with(`,"objective":"awareness"`)},
		{name: "no post", config: metaBoostConfig(`"format":"boost"`), want: "metaConfig.boostPost: format boost needs the id"},
		{name: "null post", config: metaBoostConfig(`"format":"boost","boostPost":null`), want: "metaConfig.boostPost"},
		{name: "numeric post", config: metaBoostConfig(`"format":"boost","boostPost":555`), want: `"boostPost" must be a string`},
		{name: "post URL", config: metaBoostConfig(`"format":"boost","boostPost":"https://facebook.com/555"`), want: "metaConfig.boostPost: format boost needs the id"},
		{name: "post without the format", config: metaBoostConfig(`"boostPost":"987654321_555",` + variant), want: "applies only to format boost"},
		{name: "post with single", config: metaBoostConfig(`"format":"single","boostPost":"987654321_555",` + variant), want: "applies only to format boost"},
		{name: "variants", config: with(`,` + variant), want: "metaConfig.variants"},
		{name: "leads", config: with(`,"objective":"leads"`), want: "metaConfig.objective"},
		{name: "conversions", config: with(`,"objective":"conversions","pixelId":"123"`), want: "metaConfig.pixelId"},
		{name: "lead form", config: with(`,"objective":"leads","leadFormId":"123"`), want: "metaConfig.leadFormId"},
		{name: "button", config: with(`,"callToAction":"SIGN_UP"`), want: "metaConfig.callToAction"},
		{name: "manual bidding", config: with(`,"bidding":{"strategy":"manual","bidAmount":2}`), want: "metaConfig.bidding"},
		{name: "advantage creative", config: with(`,"advantageCreative":true`), want: "metaConfig.advantageCreative"},
	})
}

// TestMeta_BoostRefusedWhileTheFlagIsOff: only the exact value "true" turns the format on. Any other is
// a 400 naming the flag, with carousel on or off, and Dispatch sends nothing.
func TestMeta_BoostRefusedWhileTheFlagIsOff(t *testing.T) {
	for _, v := range []string{"", "false", "TRUE", "1", " true"} {
		t.Setenv(constants.EnvMetaBoostPostEnabled, v)
		for _, carousel := range []string{"", "true"} {
			t.Setenv(constants.EnvMetaCarouselEnabled, carousel)
			for _, fields := range []string{metaBoostFields, `"format":"boost"`, `"boostPost":"987654321_555","variants":[{"primaryText":"P","headline":"H"}]`} {
				api := &metaBoostAPI{}
				d := api.start(t, "987654321")
				cfg := json.RawMessage(metaBoostConfig(fields))
				err := d.PreflightCreate(context.Background(), "cncf", model.ProviderMetaAds, cfg)
				if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), constants.EnvMetaBoostPostEnabled) {
					t.Errorf("flag %q, %s: PreflightCreate = %v, want a 400 naming the flag", v, fields, err)
				}
				if camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg); camp != nil || !isNoUpstreamCreate(err) {
					t.Errorf("flag %q, %s: Dispatch = %+v, %v; want nothing created", v, fields, camp, err)
				}
				if reqs := api.requests(); len(reqs) != 0 {
					t.Errorf("flag %q, %s: requests = %v, want none", v, fields, reqs)
				}
			}
		}
	}
}

// TestMeta_BoostDispatch: one ad is a complete boost, a refused ad leaves it degraded, and the campaign
// records the post in its result and config snapshot.
func TestMeta_BoostDispatch(t *testing.T) {
	t.Setenv(constants.EnvMetaBoostPostEnabled, "true")
	for adStatus, want := range map[int]string{0: campaignStatusCreated, http.StatusBadRequest: campaignStatusCreatedDegraded} {
		api := &metaBoostAPI{adStatus: adStatus}
		camp, err := api.start(t, "987654321").Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, json.RawMessage(metaBoostConfig(metaBoostFields)))
		if err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		if camp.Status != want {
			t.Errorf("ad status %d: campaign status = %q, want %q", adStatus, camp.Status, want)
		}
		if !strings.Contains(string(camp.Result), `"BoostedPostID":"987654321_555"`) || !strings.Contains(string(camp.ConfigSnapshot), `"boostPost":"987654321_555"`) || !metaIsBoost(camp) {
			t.Errorf("result = %s\nsnapshot = %s", camp.Result, camp.ConfigSnapshot)
		}
		api.mu.Lock()
		if api.creative["object_story_id"] != "987654321_555" || api.creative["object_story_spec"] != nil {
			t.Errorf("creative = %v", api.creative)
		}
		api.mu.Unlock()
	}
}

const metaBoostInstagramFields = `"format":"boost","boostInstagramMedia":"18000000000000555","instagramUserId":"17840000000000001"`

// TestMeta_PreflightCreate_BoostInstagram: an Instagram post needs its own flag only, and each flag opens
// its own kind of post.
func TestMeta_PreflightCreate_BoostInstagram(t *testing.T) {
	t.Setenv(constants.EnvMetaBoostInstagramEnabled, "true")
	t.Setenv(constants.EnvMetaBoostPostEnabled, "")
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "boost", config: metaBoostConfig(metaBoostInstagramFields)},
		{name: "a Page post", config: metaBoostConfig(metaBoostFields), want: constants.EnvMetaBoostPostEnabled},
		{name: "both", config: metaBoostConfig(metaBoostInstagramFields + `,"boostPost":"987654321_555"`), want: constants.EnvMetaBoostPostEnabled},
		{name: "a number", config: metaBoostConfig(`"format":"boost","boostInstagramMedia":18000000000000555`), want: `"boostInstagramMedia" must be a string`},
		{name: "no account", config: metaBoostConfig(`"format":"boost","boostInstagramMedia":"18000000000000555"`), want: "metaConfig.instagramUserId"},
		{name: "Facebook only", config: metaBoostConfig(metaBoostInstagramFields + `,"placements":{"facebookFeed":true,"instagramFeed":false}`), want: "metaConfig.placements"},
		{name: "without the format", config: metaBoostConfig(`"boostInstagramMedia":"18000000000000555","variants":[{"primaryText":"P","headline":"H"}]`), want: "applies only to format boost"},
	})
	t.Setenv(constants.EnvMetaBoostPostEnabled, "true")
	for _, v := range []string{"", "false", "TRUE", "1", " true"} {
		t.Setenv(constants.EnvMetaBoostInstagramEnabled, v)
		api := &metaBoostAPI{}
		d, cfg := api.start(t, "987654321"), json.RawMessage(metaBoostConfig(metaBoostInstagramFields))
		if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderMetaAds, cfg); !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), constants.EnvMetaBoostInstagramEnabled) {
			t.Errorf("flag %q: PreflightCreate = %v, want a 400 naming the flag", v, err)
		}
		if camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg); camp != nil || !isNoUpstreamCreate(err) || len(api.requests()) != 0 {
			t.Errorf("flag %q: Dispatch = %+v, %v after %v; want nothing sent", v, camp, err, api.requests())
		}
	}
}

// TestMeta_BoostInstagramDispatch: the post and its account reach the creative, and the campaign records
// the post in its result and config snapshot.
func TestMeta_BoostInstagramDispatch(t *testing.T) {
	t.Setenv(constants.EnvMetaBoostInstagramEnabled, "true")
	api := &metaBoostAPI{}
	camp, err := api.start(t, "987654321").Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, json.RawMessage(metaBoostConfig(metaBoostInstagramFields)))
	if err != nil || camp.Status != campaignStatusCreated {
		t.Fatalf("Dispatch = %+v, %v", camp, err)
	}
	if !strings.Contains(string(camp.Result), `"BoostedInstagramMediaID":"18000000000000555"`) || !strings.Contains(string(camp.ConfigSnapshot), `"boostInstagramMedia":"18000000000000555"`) || !metaIsBoost(camp) {
		t.Errorf("result = %s\nsnapshot = %s", camp.Result, camp.ConfigSnapshot)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.creative["source_instagram_media_id"] != "18000000000000555" || api.creative["instagram_user_id"] != "17840000000000001" || api.creative["object_id"] != "987654321" || api.creative["object_story_id"] != nil {
		t.Errorf("creative = %v", api.creative)
	}
}

// TestMeta_BoostOfAnotherPageSendsNothing: the post is compared with the connection's Page first.
func TestMeta_BoostOfAnotherPageSendsNothing(t *testing.T) {
	t.Setenv(constants.EnvMetaBoostPostEnabled, "true")
	api := &metaBoostAPI{}
	camp, err := api.start(t, "111").Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, json.RawMessage(metaBoostConfig(metaBoostFields)))
	if camp != nil || !isNoUpstreamCreate(err) || !strings.Contains(err.Error(), "post of another Page") {
		t.Errorf("Dispatch = %+v, %v", camp, err)
	}
	if reqs := api.requests(); len(reqs) != 0 {
		t.Errorf("requests = %v, want none", reqs)
	}
}

// TestMeta_AddMetaAd_RefusesABoost: by the snapshot's format or, when that was replaced, the result's.
func TestMeta_AddMetaAd_RefusesABoost(t *testing.T) {
	metaAddFlags(t)
	bySnapshot, byResult := metaAddRow(), metaAddRow()
	bySnapshot.ConfigSnapshot = []byte(`{"format":"Boost","boostPost":"987654321_555"}`)
	byResult.Result = []byte(`{"AccountID":"act_777","CampaignID":"555","AdSetID":"888","Format":"boost"}`)
	for name, row := range map[string]*model.Campaign{"snapshot": bySnapshot, "result": byResult} {
		api := &metaAddAPI{}
		_, err := runMetaAdd(t, api, row, metaAddBrief(), metaAdd(), nil)
		if !errors.Is(err, domain.ErrMetaAdAddUnfit) || !strings.Contains(err.Error(), "promotes an existing post") {
			t.Errorf("%s: AddMetaAd = %v", name, err)
		}
	}
}

// TestMeta_EstimateAudienceOfABoost: the estimate reads the ad set only, so the format and the post are
// neither needed nor judged, whatever the flag is.
func TestMeta_EstimateAudienceOfABoost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || strings.Contains(r.URL.String(), "555") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"estimate_ready":true,"estimate_mau_lower_bound":1200,"estimate_mau_upper_bound":1400}]}`)
	}))
	defer srv.Close()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(srv.URL))
	res, _, err := d.EstimateMetaAudience(context.Background(), "cncf", model.ProviderMetaAds, json.RawMessage(metaBoostConfig(metaBoostFields)))
	if err != nil || res.Status != "available" {
		t.Errorf("EstimateMetaAudience = %+v, %v", res, err)
	}
}

// TestMeta_PreflightCreate_UnknownFormatDoesNotOfferBoost: with carousels on and boosts off, the refusal
// of an unknown format does not list boost, which would be refused in turn.
func TestMeta_PreflightCreate_UnknownFormatDoesNotOfferBoost(t *testing.T) {
	t.Setenv(constants.EnvMetaCarouselEnabled, "true")
	t.Setenv(constants.EnvMetaBoostPostEnabled, "")
	err := checkMetaFormat(metaConfig{Format: "slideshow"})
	if err == nil || !strings.Contains(err.Error(), "is not one of single, carousel") || strings.Contains(err.Error(), "boost") {
		t.Fatalf("checkMetaFormat(slideshow) = %v, want a refusal that lists single and carousel only", err)
	}
}
