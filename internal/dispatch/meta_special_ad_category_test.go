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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// TestMeta_PreflightCreate_SpecialAdCategories: off, either field is a 400 naming the flag; on, the
// value and targeting rules are 400s, and a wrong-typed field is refused on its type.
func TestMeta_PreflightCreate_SpecialAdCategories(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		t.Setenv(constants.EnvMetaSpecialAdCategoriesEnabled, "yes")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "absent", config: `{"metaConfig":{"objective":"traffic"}}`},
			{name: "null and empty", config: `{"metaConfig":{"specialAdCategories":null,"specialAdCategoryCountries":[]}}`},
			{name: "category", config: `{"metaConfig":{"specialAdCategories":["HOUSING"]}}`,
				want: "metaConfig.specialAdCategories is disabled on this deployment (META_SPECIAL_AD_CATEGORIES_ENABLED is not \"true\")"},
			{name: "countries", config: `{"metaConfig":{"specialAdCategoryCountries":["US"]}}`,
				want: "metaConfig.specialAdCategoryCountries is disabled on this deployment"},
		})
	})
	t.Run("on", func(t *testing.T) {
		t.Setenv(constants.EnvMetaSpecialAdCategoriesEnabled, "true")
		t.Setenv(constants.EnvMetaAudienceTargetingEnabled, "true")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "valid", config: `{"metaConfig":{"specialAdCategories":["employment"],"specialAdCategoryCountries":["us"]}}`},
			{name: "credit", config: `{"metaConfig":{"specialAdCategories":["CREDIT"]}}`,
				want: "invalid campaign config: metaConfig.specialAdCategories: Meta replaced CREDIT with FINANCIAL_PRODUCTS_SERVICES"},
			{name: "countries alone", config: `{"metaConfig":{"specialAdCategoryCountries":["US"]}}`,
				want: "metaConfig.specialAdCategoryCountries: needs a specialAdCategories entry"},
			{name: "one gender", config: `{"metaConfig":{"specialAdCategories":["HOUSING"],"targeting":{"genders":["male"]}}}`,
				want: "metaConfig.targeting: for a campaign in a special ad category, genders must be omitted"},
			{name: "a string, broken budget", config: `{"metaConfig":{"budget":"lots","specialAdCategories":"HOUSING"}}`,
				want: `invalid campaign config: metaConfig: "specialAdCategories" must be a list of strings`},
			{name: "two case-variant keys", config: `{"metaConfig":{"specialAdCategories":["HOUSING"],"SpecialAdCategories":null}}`,
				want: `more than one specialAdCategories key ("SpecialAdCategories", "specialAdCategories")`},
		})
	})
}

// TestMeta_DispatchCarriesSpecialAdCategories: on, the category and the targeted country reach the
// campaign and the config snapshot records the category; off, Dispatch refuses before any request.
func TestMeta_DispatchCarriesSpecialAdCategories(t *testing.T) {
	t.Setenv(constants.EnvMetaSpecialAdCategoriesEnabled, "true")
	var (
		mu       sync.Mutex
		campaign map[string]any
		requests int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		requests++
		switch {
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			b, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(b, &campaign); err != nil {
				t.Errorf("decode body: %v", err)
			}
			_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
		default:
			_, _ = io.WriteString(w, `{"id":"120200000000456"}`)
		}
	}))
	defer srv.Close()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{},
		meta.WithBaseURL(srv.URL), meta.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }))
	cfg := json.RawMessage(`{"metaConfig":{"budget":100,"startDate":"2099-01-01","endDate":"2099-02-01","geoTargets":["US"],
		"objective":"traffic","specialAdCategories":["employment"],"variants":[{"primaryText":"Join us","headline":"KubeCon"}]}}`)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if !strings.Contains(string(camp.ConfigSnapshot), `"specialAdCategories":["employment"]`) {
		t.Errorf("snapshot does not record the category: %s", camp.ConfigSnapshot)
	}
	mu.Lock()
	if !reflect.DeepEqual(campaign["special_ad_categories"], []any{"EMPLOYMENT"}) || !reflect.DeepEqual(campaign["special_ad_category_country"], []any{"US"}) {
		t.Errorf("campaign body = %v", campaign)
	}
	requests = 0
	mu.Unlock()

	t.Setenv(constants.EnvMetaSpecialAdCategoriesEnabled, "false")
	camp, err = d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg)
	var nuc interface{ NoUpstreamCreate() bool }
	if camp != nil || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() || !strings.Contains(err.Error(), constants.EnvMetaSpecialAdCategoriesEnabled) {
		t.Fatalf("Dispatch with the flag off = %+v, %v; want a NoUpstreamCreate refusal naming the flag", camp, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 0 {
		t.Fatalf("%d requests with the flag off, want 0", requests)
	}
}

// TestMeta_WriteTargeting_SpecialAdCategory: a campaign Meta lists in a category refuses a location
// change, targeting the category does not allow and a lookalike, and still takes what it allows.
// The create flag is off throughout: the rules follow the campaign.
func TestMeta_WriteTargeting_SpecialAdCategory(t *testing.T) {
	inCategory := func(list string) string {
		return strings.Replace(metaSchedCampaign, "{", `{"special_ad_categories":`+list+`,`, 1)
	}
	ages := &model.MetaTargetingChange{AgeMin: metaAge30()}
	for _, list := range []string{`[]`, `["NONE"]`, `["ISSUES_ELECTIONS_POLITICS"]`} {
		s := newMetaTargetingStub(t, metaTargetingAnswers{campaign: inCategory(list)})
		if err := s.write(metaTargetingCampaign(), ages); err != nil {
			t.Errorf("%s: WriteTargeting = %v, want no restriction", list, err)
		}
	}
	unreadable := newMetaTargetingStub(t, metaTargetingAnswers{campaign: inCategory(`"HOUSING"`)})
	if err := unreadable.write(metaTargetingCampaign(), ages); err == nil {
		t.Error("an unreadable category did not stop the update")
	}
	assertNoMetaWrite(t, unreadable.requests())
	for _, tc := range []struct {
		name, reason string
		m            *model.MetaTargetingChange
	}{
		{"locations", "change its locations in Meta Ads Manager", &model.MetaTargetingChange{Countries: []string{"US", "CA"}}},
		{"ages", "age_min must be 18", &model.MetaTargetingChange{AgeMin: metaAge30()}},
		{"interests", "interests are not supported", &model.MetaTargetingChange{Interests: []string{"11"}}},
		{"lookalike", "is a lookalike", &model.MetaTargetingChange{CustomAudiences: []string{"901"}}},
		{"ineligible audience", "is not one Meta allows", &model.MetaTargetingChange{CustomAudiences: []string{"902"}}},
		{"held locations beside a change", "", &model.MetaTargetingChange{Locales: []int{24}, Countries: []string{"US"}}},
		{"allowed", "", &model.MetaTargetingChange{Locales: []int{24}, Interests: []string{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			audience := `{"id":"901","account_id":"777","subtype":"LOOKALIKE"}`
			if slices.Contains(tc.m.CustomAudiences, "902") {
				audience = `{"id":"902","account_id":"777","subtype":"CUSTOM","is_eligible_for_sac_campaigns":false}`
			}
			s := newMetaTargetingStub(t, metaTargetingAnswers{campaign: inCategory(`["HOUSING"]`), audience: audience})
			c := metaTargetingCampaign()
			c.ConfigSnapshot = json.RawMessage(`{"geoTargets":["US"],"targeting":{}}`) // an update-campaign edit dropped the category
			err := s.write(c, tc.m)
			if tc.reason == "" {
				if err != nil || len(metaWrites(s.requests())) != 1 {
					t.Fatalf("WriteTargeting = %v with %d writes, want one write", err, len(metaWrites(s.requests())))
				}
				return
			}
			r := new(rejectedTargetingError)
			if !errors.Is(err, domain.ErrTargetingRejected) || !errors.As(err, &r) || !strings.Contains(r.reason, tc.reason) {
				t.Fatalf("err = %v, want a rejection saying %q", err, tc.reason)
			}
			assertNoMetaWrite(t, s.requests())
		})
	}
}

// Locations the ad set already targets are recorded with no write, in a category too, so a retry
// after a confirmed change whose row update failed reconciles.
func TestMeta_WriteTargeting_SpecialAdCategoryRecordsHeldLocations(t *testing.T) {
	s := newMetaTargetingStub(t, metaTargetingAnswers{campaign: strings.Replace(metaSchedCampaign, "{", `{"special_ad_categories":["HOUSING"],`, 1)})
	if err := s.write(metaTargetingCampaign(), &model.MetaTargetingChange{Countries: []string{"US"}}); err != nil {
		t.Fatalf("WriteTargeting: %v", err)
	}
	assertNoMetaWrite(t, s.requests())
}
