// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const twoAdSets = `[{"name":"US","budget":10.1,"geoTargets":["US"]},{"name":"UK","budget":20.2,"geoTargets":["GB"]}]`

func TestMeta_PreflightCreate_AdSetsFlagOff(t *testing.T) {
	for _, v := range []string{"", "TRUE", "1"} {
		t.Setenv(constants.EnvMetaAdSetsEnabled, v)
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "absent", config: `{"metaConfig":{"geoTargets":["US"],"budget":5}}`},
			{name: "null", config: `{"metaConfig":{"adSets":null}}`},
			{name: "sent", config: `{"metaConfig":{"adSets":` + twoAdSets + `}}`,
				want: `metaConfig.adSets is disabled on this deployment (META_AD_SETS_ENABLED is not "true")`},
			{name: "case variant", config: `{"metaConfig":{"ADSETS":` + twoAdSets + `}}`, want: "metaConfig.adSets is disabled"},
		})
	}
}

func TestMeta_PreflightCreate_AdSetsFlagOn(t *testing.T) {
	t.Setenv(constants.EnvMetaAdSetsEnabled, "true")
	t.Setenv(constants.EnvMetaAudienceTargetingEnabled, "true")
	t.Setenv(constants.EnvMetaSpecialAdCategoriesEnabled, "true")
	t.Setenv(constants.EnvMetaCostCapEnabled, "true")
	t.Setenv(constants.EnvMetaCarouselEnabled, "true")
	with := func(sets, rest string) string { return `{"metaConfig":{"adSets":` + sets + rest + `}}` }
	entry := func(second string) string { return `[{"name":"US","budget":10,"geoTargets":["US"]},` + second + `]` }
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "two", config: with(twoAdSets, "")},
		{name: "beside empty campaign-level fields", config: with(twoAdSets, `,"budget":0,"geoTargets":null,"targeting":null`)},
		{name: "empty list", config: with(`[]`, ""), want: "metaConfig.adSets: is empty"},
		{name: "one", config: with(`[{"name":"a","budget":1}]`, ""), want: "holds 1 ad sets"},
		{name: "not a list", config: with(`{}`, ""), want: "metaConfig.adSets: must be a list"},
		{name: "unknown field", config: with(entry(`{"name":"b","budget":1,"bidding":{}}`), ""), want: "with no other field"},
		{name: "unknown targeting field", config: with(entry(`{"name":"b","budget":1,"targeting":{"agemin2":1}}`), ""), want: "with no other field"},
		{name: "mistyped budget", config: with(entry(`{"name":"b","budget":"1"}`), ""), want: "metaConfig.adSets: must be a list"},
		{name: "null entry", config: with(entry(`null`), ""), want: "entry 2: name: is required"},
		{name: "two keys", config: with(twoAdSets, `,"AdSets":`+twoAdSets), want: "more than one key"},
		{name: "campaign budget", config: with(twoAdSets, `,"budget":5`), want: "metaConfig.budget: cannot be combined with adSets"},
		{name: "mistyped campaign budget", config: with(twoAdSets, `,"budget":"5"`), want: "metaConfig.budget: cannot be combined with adSets"},
		{name: "budget as an empty list", config: with(twoAdSets, `,"budget":[]`), want: "metaConfig.budget: cannot be combined with adSets"},
		{name: "geoTargets as 0", config: with(twoAdSets, `,"geoTargets":0`), want: "metaConfig.geoTargets: cannot be combined with adSets"},
		{name: "targeting as an empty list", config: with(twoAdSets, `,"targeting":[]`), want: "\"targeting\" must be an object"},
		{name: "campaign geo", config: with(twoAdSets, `,"geoTargets":["US"]`), want: "metaConfig.geoTargets: cannot be combined with adSets"},
		{name: "campaign targeting", config: with(twoAdSets, `,"targeting":{}`), want: "metaConfig.targeting: cannot be combined with adSets"},
		{name: "carousel", config: with(twoAdSets, `,"format":"carousel","variants":[{"primaryText":"a","headline":"b","imageUrl":"https://x.example/a.png"},{"primaryText":"a","headline":"b","imageUrl":"https://x.example/a.png"}]`), want: "metaConfig.adSets: needs format"},
		{name: "EU without disclosures", config: with(entry(`{"name":"b","budget":1,"geoTargets":["DE"]}`), ""), want: "metaConfig.adSets entry 2: EU DSA disclosures are required"},
		{name: "bad targeting", config: with(entry(`{"name":"b","budget":1,"targeting":{"ageMin":5}}`), ""), want: "metaConfig.adSets entry 2: targeting"},
		{name: "a targeting field whose flag is off", config: with(entry(`{"name":"b","budget":1,"targeting":{"interests":["6003"]}}`), ""), want: "metaConfig.adSets entry 2: targeting.interests is disabled"},
		{name: "special ad category", config: with(entry(`{"name":"b","budget":1,"targeting":{"ageMin":30}}`), `,"specialAdCategories":["HOUSING"]`), want: "metaConfig.adSets entry 2: "},
		{name: "cost cap", config: with(entry(`{"name":"b","budget":4}`), `,"costCap":5`), want: "metaConfig.adSets entry 2: costCap: 5 is not below the budget 4"},
	})
}

func TestMeta_AdSetsHelpers(t *testing.T) {
	var cfg metaConfig
	if err := json.Unmarshal([]byte(`{"variants":[{},{},{}],"adSets":`+twoAdSets+`}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if got := metaRequestedAds(cfg); got != 6 {
		t.Errorf("requested ads = %d, want 6", got)
	}
	if got := metaRowBudget(cfg); got != 30.3 {
		t.Errorf("row budget = %v, want 30.3", got)
	}
	if got := metaRowBudget(metaConfig{Budget: 1.234}); got != 1.234 {
		t.Errorf("a create with one ad set recorded %v", got)
	}
	cfg.AdSets[0].GeoTargets = []string{"https://x.example/?token=secret"}
	snap, _ := json.Marshal(metaSnapshotConfig(cfg))
	if strings.Contains(string(snap), "secret") || !strings.Contains(string(snap), `"name":"UK","budget":20.2`) || cfg.AdSets[0].GeoTargets[0] == "" {
		t.Errorf("snapshot = %s", snap)
	}
	if one, _ := json.Marshal(metaSnapshotConfig(metaConfig{})); strings.Contains(string(one), "adSets") {
		t.Errorf("a snapshot without adSets names them: %s", one)
	}
}

// TestEveryMetaAdSetFieldIsClassifiedForTheMarketingOpsGate: an entry's targeting is gated field by
// field like the campaign's, wherever the entry stands, and a new entry field must be classified here.
func TestEveryMetaAdSetFieldIsClassifiedForTheMarketingOpsGate(t *testing.T) {
	known := map[string]bool{"name": true, "budget": true, "geoTargets": true, "targeting": true}
	typ := reflect.TypeOf(meta.AdSetInput{})
	for i := 0; i < typ.NumField(); i++ {
		if name := strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]; !known[name] {
			t.Errorf("metaConfig.adSets[].%s is not classified for the marketing-ops gate", name)
		}
	}
	gated := map[string]bool{"customAudiences": true, "excludedCustomAudiences": true}
	targeting := reflect.TypeOf(meta.AudienceTargeting{})
	for i := 0; i < targeting.NumField(); i++ {
		name := strings.Split(targeting.Field(i).Tag.Get("json"), ",")[0]
		value := `["1"]`
		if targeting.Field(i).Type.Kind() != reflect.Slice {
			value = `null`
		}
		got := service.MetaMarketingOpsInputs(json.RawMessage(`{"metaConfig":{"adSets":[{},null,{"targeting":{"` + name + `":` + value + `}}]}}`))
		var want []string
		if gated[name] {
			want = []string{"adSets entry 3 targeting." + name}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("MetaMarketingOpsInputs(%s) = %v, want %v", name, got, want)
		}
	}
}

// The dispatcher creates every ad set, records them and their total budget, and degrades the campaign
// when one of the ads is missing.
func TestMeta_Dispatch_SeveralAdSets(t *testing.T) {
	t.Setenv(constants.EnvMetaAdSetsEnabled, "true")
	config := json.RawMessage(`{"metaConfig":{"startDate":"2099-01-01","endDate":"2099-02-01","variants":[{"primaryText":"Join us","headline":"KubeCon"}],"adSets":` + twoAdSets + `}}`)
	for name, refuseAd := range map[string]int{"all ads": 0, "one ad refused": 2} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			sets, ads := 0, 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet:
					_, _ = io.WriteString(w, `{"name":"LF","account_status":1,"currency":"USD"}`)
				case strings.HasSuffix(r.URL.Path, "/adsets"):
					sets++
					_, _ = fmt.Fprintf(w, `{"id":"%d"}`, 200+sets)
				case strings.HasSuffix(r.URL.Path, "/ads"):
					if ads++; ads == refuseAd {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					_, _ = fmt.Fprintf(w, `{"id":"%d"}`, 400+ads)
				default:
					_, _ = io.WriteString(w, `{"id":"100"}`)
				}
			}))
			defer srv.Close()
			c, err := cascadeDispatcher(srv).Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, config)
			if err != nil {
				t.Fatal(err)
			}
			if got := model.MetaRecordedAdSetIDs(c.Result); !reflect.DeepEqual(got, []string{"201", "202"}) || metaAdSetID(c) != "" || !metaSeveralAdSets(c) {
				t.Errorf("recorded ad sets %v, single %q", got, metaAdSetID(c))
			}
			if degraded := c.Status == campaignStatusCreatedDegraded; degraded != (refuseAd > 0) {
				t.Errorf("status = %s", c.Status)
			}
			if c.BudgetAmount == nil || *c.BudgetAmount != 30.3 {
				t.Errorf("row budget = %v, want the sum", c.BudgetAmount)
			}
		})
	}
	// Dispatch applies the entry checks itself: a targeting field whose flag is off sends nothing.
	t.Setenv(constants.EnvMetaAudienceTargetingEnabled, "true")
	t.Setenv(constants.EnvMetaInterestTargetingEnabled, "")
	srv, seen := severalServer(t, nil)
	gated := json.RawMessage(strings.Replace(string(config), `"geoTargets":["GB"]`, `"geoTargets":["GB"],"targeting":{"interests":["6003"]}`, 1))
	c, err := cascadeDispatcher(srv).Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, gated)
	if c != nil || !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), "metaConfig.adSets entry 2: targeting.interests is disabled") || len(seen()) != 0 {
		t.Errorf("gated targeting: %v, %v, requests %v", c, err, seen())
	}
	// With the flag off, Dispatch itself refuses it before any request.
	t.Setenv(constants.EnvMetaAdSetsEnabled, "")
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL("http://127.0.0.1:0"))
	if c, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, config); c != nil || !errors.Is(err, domain.ErrCreateConfigInvalid) {
		t.Errorf("flag off: %v, %v", c, err)
	}
}

func severalAdSetsRow() *model.Campaign {
	return &model.Campaign{PlatformCampaignID: "23847290",
		Result: []byte(`{"CampaignID":"23847290","AccountID":"act_777","AdSetID":"","AdSets":[{"AdSetID":"901","Name":"US"},{"AdSetID":"902","Name":"UK"}],"Ads":[{"Variant":1,"AdSetID":"901","AdID":"111"},{"Variant":1,"AdSetID":"902","AdID":"222"}]}`)}
}

// severalServer answers a cascade over ad sets 901 (ad 111) and 902 (ad 222), each object at the status
// states gives it, else PAUSED.
func severalServer(t *testing.T, states map[string]string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		seen = append(seen, r.Method+" "+r.URL.Path)
		id := strings.TrimPrefix(r.URL.Path, "/")
		parent := map[string]string{"111": "901", "222": "902"}[id]
		status := states[id]
		if status == "" {
			status = meta.StatusPaused
		}
		switch {
		case r.Method == http.MethodPost:
			_, _ = io.WriteString(w, `{"success":true}`)
		case id == "901/ads":
			_, _ = io.WriteString(w, `{"data":[{"id":"111"}]}`)
		case id == "902/ads":
			_, _ = io.WriteString(w, `{"data":[{"id":"222"}]}`)
		default:
			_, _ = io.WriteString(w, `{"id":"`+id+`","adset_id":"`+parent+`","campaign_id":"23847290","account_id":"777","status":"`+status+`"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func TestMeta_ToggleStatus_SeveralAdSets(t *testing.T) {
	held := func(id string) *model.Campaign {
		row := severalAdSetsRow()
		res, err := model.WithMetaAdSetPause(row.Result, id, true)
		if err != nil {
			t.Fatal(err)
		}
		row.Result = res
		return row
	}
	run := func(row *model.Campaign, states map[string]string, status string) (string, error) {
		srv, seen := severalServer(t, states)
		err := cascadeDispatcher(srv).ToggleStatus(context.Background(), "proj", model.ProviderMetaAds, row, status)
		return strings.Join(seen(), ","), err
	}
	const lists = "GET /901/ads,GET /902/ads"
	if got, err := run(severalAdSetsRow(), nil, model.CampaignRunActive); err != nil || got != lists+",POST /111,POST /901,POST /222,POST /902,POST /23847290" {
		t.Errorf("resume: %s %v", got, err)
	}
	if got, err := run(held("901"), nil, model.CampaignRunActive); err != nil || got != "GET /901,"+lists+",POST /111,POST /222,POST /902,POST /23847290" {
		t.Errorf("resume with 901 held: %s %v", got, err)
	}
	if got, err := run(held("902"), map[string]string{"902": "ACTIVE"}, model.CampaignRunActive); !errors.Is(err, domain.ErrMetaHeldAdSetActive) || strings.Contains(got, "POST") {
		t.Errorf("resume with 902 held but serving: %s %v", got, err)
	}
	// A held ad set deleted on Meta is left alone, ads included, and does not stop the other one.
	for _, gone := range []string{meta.StatusDeleted, meta.StatusArchived} {
		if got, err := run(held("901"), map[string]string{"901": gone}, model.CampaignRunActive); err != nil || got != "GET /901,GET /902/ads,POST /222,POST /902,POST /23847290" {
			t.Errorf("resume with 901 held and %s: %s %v", gone, got, err)
		}
		// Its own ad 111, paused on record, is not read either: one that cannot be read must not stop 902.
		row := held("901")
		row.Result, _ = model.WithMetaUserPausedAd(row.Result, "111", true)
		if got, err := run(row, map[string]string{"901": gone, "111": "UNREADABLE"}, model.CampaignRunActive); err != nil || got != "GET /901,GET /902/ads,POST /222,POST /902,POST /23847290" {
			t.Errorf("resume with 901 and its ad 111 held, 901 %s: %s %v", gone, got, err)
		}
	}
	row := severalAdSetsRow()
	row.Result, _ = model.WithMetaUserPausedAd(row.Result, "222", true)
	if got, err := run(row, nil, model.CampaignRunActive); err != nil || strings.Contains(got, "POST /222") || !strings.Contains(got, "POST /902") {
		t.Errorf("resume with ad 222 held: %s %v", got, err)
	}
	if got, err := run(row, map[string]string{"222": "ACTIVE"}, model.CampaignRunActive); !errors.Is(err, domain.ErrMetaHeldAdActive) || strings.Contains(got, "POST") {
		t.Errorf("resume with ad 222 held but serving: %s %v", got, err)
	}
	if got, err := run(held("901"), nil, model.CampaignRunPaused); err != nil || !strings.HasPrefix(got, "POST /23847290,") || !strings.Contains(got, "POST /901") || !strings.Contains(got, "POST /902") {
		t.Errorf("pause: %s %v", got, err)
	}
}

// The ad set and ad levers activate any recorded ad set and refuse one that is not recorded.
func TestMeta_Levers_SeveralAdSets(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		adSet, ad string
		ok        bool
	}{{"901", "111", true}, {"902", "222", true}, {"903", "333", false}} {
		srv, seen := severalServer(t, nil)
		d := cascadeDispatcher(srv)
		_, setErr := d.ToggleMetaAdSetStatus(ctx, "proj", model.ProviderMetaAds, severalAdSetsRow(), tc.adSet, model.MetaAdSetStatusActive, nil)
		_, adErr := d.ToggleMetaAdStatus(ctx, "proj", model.ProviderMetaAds, severalAdSetsRow(), tc.adSet, tc.ad, model.MetaAdSetStatusActive, nil)
		if tc.ok && (setErr != nil || adErr != nil) {
			t.Errorf("%s: %v, %v", tc.adSet, setErr, adErr)
		}
		if !tc.ok && (!errors.Is(setErr, domain.ErrMetaAdSetNotRecorded) || !errors.Is(adErr, domain.ErrMetaAdNotRecorded) || len(seen()) != 0) {
			t.Errorf("%s: %v, %v, requests %v", tc.adSet, setErr, adErr, seen())
		}
	}
}

// An edit that does not say which ad set it is for, or names one the row does not record, is refused
// before any request, and so is any bid edit. An end date needs no id, only recorded ad sets.
func TestMeta_Edits_SeveralAdSets(t *testing.T) {
	t.Setenv(constants.EnvMetaScheduleUpdateEnabled, "true")
	t.Setenv(constants.EnvMetaTargetingUpdateEnabled, "true")
	t.Setenv(constants.EnvMetaAudienceTargetingEnabled, "true")
	ctx := context.Background()
	failedEarly := &model.Campaign{PlatformCampaignID: "23847290", Result: []byte(`{"AccountID":"act_777"}`), ConfigSnapshot: []byte(`{"adSets":[{},{}]}`)}
	for name, row := range map[string]*model.Campaign{"recorded": severalAdSetsRow(), "none created": failedEarly} {
		srv, seen := severalServer(t, nil)
		d := cascadeDispatcher(srv)
		if err := d.WriteBid(ctx, "proj", model.ProviderMetaAds, row, model.BidChange{Amount: 1, Type: model.BidTypeCPC}); !errors.Is(err, domain.ErrMetaSeveralAdSets) {
			t.Errorf("%s, bid: %v", name, err)
		}
		for _, id := range []string{"", "903"} {
			_, addErr := d.AddMetaAd(ctx, "proj", model.ProviderMetaAds, row, testBrief(), model.MetaAdAdd{AdSetID: id})
			edits := map[string]error{
				"budget":    d.WriteBudget(ctx, "proj", model.ProviderMetaAds, row, model.BudgetChange{Amount: 5, Type: model.BudgetDaily, AdSetID: id}),
				"targeting": d.WriteTargeting(ctx, "proj", model.ProviderMetaAds, row, model.TargetingChange{Meta: &model.MetaTargetingChange{AdSetID: id, AgeMin: metaAge30()}}),
				"add ad":    addErr,
			}
			want, text := domain.ErrMetaSeveralAdSets, "several ad sets"
			if id != "" {
				want, text = domain.ErrMetaAdSetNotRecorded, ""
			}
			if name == "none created" {
				edits["schedule"] = d.WriteSchedule(ctx, "proj", model.ProviderMetaAds, row, model.ScheduleChange{EndDate: "2099-03-01"})
				want, text = nil, "was created"
			}
			for edit, err := range edits {
				if err == nil || (want != nil && !errors.Is(err, want)) || !strings.Contains(err.Error(), text) || strings.Contains(err.Error(), "adopted") {
					t.Errorf("%s, %s with id %q: %v", name, edit, id, err)
				}
			}
		}
		if got := seen(); len(got) != 0 {
			t.Errorf("%s: requests %v", name, got)
		}
	}
	if metaSeveralAdSets(metaToggleCampaign("23847290", "999")) || metaSeveralAdSets(&model.Campaign{}) || metaSeveralAdSets(nil) {
		t.Error("a campaign with one ad set, or none, was read as having several")
	}
}

func TestMeta_EstimateAudience_RefusesAdSets(t *testing.T) {
	_, err := metaEstimateInput(json.RawMessage(`{"metaConfig":{"adSets":` + twoAdSets + `}}`))
	if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), "an estimate is for one ad set") {
		t.Errorf("err = %v", err)
	}
}

func TestMeta_RecordedTargeting_SeveralAdSets(t *testing.T) {
	got := metaRecordedTargeting(&model.Campaign{ConfigSnapshot: []byte(`{"adSets":[{},{}]}`)})
	if got.regions != nil || got.cities != nil || got.schedule == nil {
		t.Errorf("recorded = %+v, want no regions or cities", got)
	}
}
