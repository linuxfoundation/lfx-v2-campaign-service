// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func TestNormalizeSpecialAdCategories(t *testing.T) {
	for _, tc := range []struct {
		name            string
		cats, countries []string
		wantCats        []string
		wantCountries   []string
		refusal         string
	}{
		{name: "none"},
		{name: "normalized", cats: []string{" housing ", "EMPLOYMENT", "Housing"}, countries: []string{"us", "CA", "US"},
			wantCats: []string{"EMPLOYMENT", "HOUSING"}, wantCountries: []string{"CA", "US"}},
		{name: "financial, no countries", cats: []string{"FINANCIAL_PRODUCTS_SERVICES"}, wantCats: []string{"FINANCIAL_PRODUCTS_SERVICES"}},
		{name: "credit", cats: []string{"CREDIT"}, refusal: "send that instead"},
		{name: "political", cats: []string{"ISSUES_ELECTIONS_POLITICS"}, refusal: "not supported by this service"},
		{name: "none keyword", cats: []string{"NONE"}, refusal: `"NONE" is not one of EMPLOYMENT, FINANCIAL_PRODUCTS_SERVICES, HOUSING`},
		{name: "blank", cats: []string{""}, refusal: "is not one of"},
		{name: "unknown country", cats: []string{"HOUSING"}, countries: []string{"USA"}, refusal: "is not an ISO 3166-1 alpha-2 country code"},
		{name: "countries alone", countries: []string{"US"}, refusal: "needs a specialAdCategories entry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cats, countries, err := NormalizeSpecialAdCategories(tc.cats, tc.countries)
			if tc.refusal != "" {
				if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), tc.refusal) {
					t.Fatalf("err = %v, want a config refusal containing %q", err, tc.refusal)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(cats, tc.wantCats) || !reflect.DeepEqual(countries, tc.wantCountries) {
				t.Fatalf("got %v, %v, %v; want %v, %v", cats, countries, err, tc.wantCats, tc.wantCountries)
			}
		})
	}
}

func TestCheckSpecialAdCategoryTargeting(t *testing.T) {
	n := func(v int) *int { return &v }
	yes, no := true, false
	for _, tc := range []struct {
		name string
		t    *AudienceTargeting
		want string
	}{
		{"nil", nil, ""},
		{"defaults, both genders and the allowed fields", &AudienceTargeting{AgeMin: n(18), AgeMax: n(65), Genders: []string{"male", "female"},
			AdvantageAudience: &no, Locales: []int{6}, DevicePlatforms: []string{"mobile"}, Regions: []string{"3847"}, CustomAudiences: []string{"901"}, Interests: []string{}}, ""},
		{"ageMin", &AudienceTargeting{AgeMin: n(25)}, "ageMin must be 18"},
		{"ageMax", &AudienceTargeting{AgeMax: n(64)}, "ageMax must be 65"},
		{"one gender, twice", &AudienceTargeting{Genders: []string{"male", "Male"}}, "genders must be omitted"},
		{"interests", &AudienceTargeting{Interests: []string{"1"}}, "interests"},
		{"behaviors", &AudienceTargeting{Behaviors: []string{"1"}}, "behaviors"},
		{"work positions", &AudienceTargeting{WorkPositions: []string{"1"}}, "workPositions"},
		{"narrow", &AudienceTargeting{Narrow: []DetailedTargetingGroup{{Interests: []string{"1"}}}}, "narrow is not supported"},
		{"cities", &AudienceTargeting{Cities: []string{"1"}}, "cities need a cityRadius"},
		{"cities, small radius", &AudienceTargeting{Cities: []string{"1"}, CityRadius: &CityRadius{24, "kilometer"}}, "cities need a cityRadius"},
		{"cities, wide radius", &AudienceTargeting{Cities: []string{"1"}, CityRadius: &CityRadius{15, "Mile"}}, ""},
		{"advantage audience", &AudienceTargeting{AdvantageAudience: &yes}, "advantageAudience true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckSpecialAdCategoryTargeting(tc.t)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected refusal: %v", err)
				}
				return
			}
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a config refusal containing %q", err, tc.want)
			}
		})
	}
}

// The category reaches the CAMPAIGN with its countries: the targeted ones unless the caller names
// a wider list. Without a category the campaign is sent the empty list and no country, as before.
func TestCreateCampaign_SpecialAdCategoryReachesTheCampaign(t *testing.T) {
	for _, tc := range []struct {
		name            string
		cats, countries []string
		wantCats        any
		wantCountries   any
	}{
		{"none", nil, nil, []any{}, nil},
		{"targeted countries by default", []string{"employment"}, nil, []any{"EMPLOYMENT"}, []any{"CA", "US"}},
		{"a wider list", []string{"HOUSING"}, []string{"US", "CA", "GB"}, []any{"HOUSING"}, []any{"CA", "GB", "US"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			campaign, adSet := newBodyCapture(), newBodyCapture()
			srv := spendCapServer(t, "USD", campaign, adSet)
			in := metaFieldInput()
			in.GeoTargets = []string{"US", "CA"}
			in.SpecialAdCategories, in.SpecialAdCategoryCountries = tc.cats, tc.countries
			if _, err := biddingClient(srv.URL, 0).CreateCampaign(context.Background(), in); err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			body := campaign.get()
			if !reflect.DeepEqual(body["special_ad_categories"], tc.wantCats) || !reflect.DeepEqual(body["special_ad_category_country"], tc.wantCountries) {
				t.Fatalf("campaign body = %v, want categories %v and countries %v", body, tc.wantCats, tc.wantCountries)
			}
			if _, has := body["special_ad_category_country"]; has != (tc.wantCountries != nil) {
				t.Fatalf("special_ad_category_country present = %v", has)
			}
		})
	}
}

// Each broken rule stops the create before any write; a campaign in no category may still use a
// lookalike.
func TestCreateCampaign_SpecialAdCategoryRefusalsCreateNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*CampaignInput)
		want   string
	}{
		{"category value", func(in *CampaignInput) { in.SpecialAdCategories = []string{"CREDIT"} }, "FINANCIAL_PRODUCTS_SERVICES"},
		{"targeting", func(in *CampaignInput) { in.Targeting = &AudienceTargeting{Genders: []string{"male"}} }, "genders must be omitted"},
		{"countries miss a target", func(in *CampaignInput) { in.SpecialAdCategoryCountries = []string{"CA"} }, "does not include US"},
		{"countries miss a region's country", func(in *CampaignInput) {
			in.GeoTargets, in.SpecialAdCategoryCountries = nil, []string{"US"}
			in.Targeting = &AudienceTargeting{Regions: []string{"3847"}}
		}, "does not include CA"},
		{"included lookalike", func(in *CampaignInput) { in.Targeting = &AudienceTargeting{CustomAudiences: []string{"901"}} }, "customAudiences audience \"901\" is a lookalike"},
		{"excluded lookalike", func(in *CampaignInput) { in.Targeting = &AudienceTargeting{ExcludedCustomAudiences: []string{"901"}} }, "excludedCustomAudiences audience \"901\" is a lookalike"},
		{"ineligible audience", func(in *CampaignInput) { in.Targeting = &AudienceTargeting{CustomAudiences: []string{"903", "902"}} }, "customAudiences audience \"902\" is not one Meta allows"},
		{"ineligible excluded audience", func(in *CampaignInput) {
			in.Targeting = &AudienceTargeting{ExcludedCustomAudiences: []string{"902"}}
		}, "excludedCustomAudiences audience \"902\" is not one Meta allows"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var writes []string
			srv := specialAdCategoryServer(t, &mu, &writes, `{"id":"120100000000123"}`, http.StatusOK)
			in := metaFieldInput()
			in.GeoTargets = []string{"US"}
			in.SpecialAdCategories = []string{"HOUSING"}
			tc.mutate(&in)
			res, err := biddingClient(srv.URL, 0).CreateCampaign(context.Background(), in)
			var refusal *domain.PreflightRefusal
			if res != nil || !errors.As(err, &refusal) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCampaign = %+v, %v; want a refusal containing %q", res, err, tc.want)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(writes) != 0 {
				t.Fatalf("writes = %v, want none", writes)
			}
		})
	}
	t.Run("an audience Meta says nothing about", func(t *testing.T) {
		var mu sync.Mutex
		var writes []string
		srv := specialAdCategoryServer(t, &mu, &writes, "", http.StatusOK)
		in := metaFieldInput()
		in.SpecialAdCategories = []string{"HOUSING"}
		in.Targeting = &AudienceTargeting{CustomAudiences: []string{"904"}}
		res, err := biddingClient(srv.URL, 0).CreateCampaign(context.Background(), in)
		if res != nil || err == nil || !strings.Contains(err.Error(), "Meta did not say whether") || len(writes) != 0 {
			t.Fatalf("CreateCampaign = %+v, %v with writes %v; want an error and no write", res, err, writes)
		}
	})
	t.Run("a lookalike without a category proceeds", func(t *testing.T) {
		var mu sync.Mutex
		var writes []string
		srv := specialAdCategoryServer(t, &mu, &writes, "", http.StatusOK)
		in := metaFieldInput()
		in.Targeting = &AudienceTargeting{CustomAudiences: []string{"901"}}
		if _, err := biddingClient(srv.URL, 0).CreateCampaign(context.Background(), in); err != nil {
			t.Fatalf("CreateCampaign: %v", err)
		}
	})
}

// The eligibility read carries the categories, the resolved countries and the bare account id.
func TestCreateCampaign_AsksWhetherAnAudienceIsEligible(t *testing.T) {
	var mu sync.Mutex
	var asked []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/903" {
			mu.Lock()
			asked = append(asked, r.URL.Query())
			mu.Unlock()
			_, _ = io.WriteString(w, `{"id":"903","account_id":"777","subtype":"CUSTOM","is_eligible_for_sac_campaigns":true}`)
			return
		}
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"120200000000456"}`)
	}))
	t.Cleanup(srv.Close)
	in := metaFieldInput()
	in.GeoTargets = []string{"US", "CA"}
	in.SpecialAdCategories = []string{"HOUSING"}
	in.Targeting = &AudienceTargeting{CustomAudiences: []string{"903"}}
	if _, err := biddingClient(srv.URL, 0).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 2 {
		t.Fatalf("audience reads = %d, want the ownership and the eligibility read", len(asked))
	}
	q := asked[1]
	if q.Get("fields") != "id,is_eligible_for_sac_campaigns" || q.Get("ad_account_id") != "777" ||
		q.Get("special_ad_categories") != `["HOUSING"]` || q.Get("special_ad_category_countries") != `["CA","US"]` {
		t.Fatalf("eligibility read = %v", q)
	}
}

// A create that reuses a campaign by name sends no campaign POST, so the categories and countries
// it holds must already be the requested ones.
func TestCreateCampaign_ReusedCampaignSpecialAdCategoriesMustMatch(t *testing.T) {
	for _, tc := range []struct {
		name, campaign, want string
		status               int
	}{
		{"match, in another order", `{"special_ad_categories":["HOUSING","EMPLOYMENT"],"special_ad_category_country":["US","CA"]}`, "", http.StatusOK},
		{"other category", `{"special_ad_categories":["HOUSING"],"special_ad_category_country":["US","CA"]}`, "other special ad categories or countries", http.StatusOK},
		{"other countries", `{"special_ad_categories":["HOUSING","EMPLOYMENT"],"special_ad_category_country":["US"]}`, "other special ad categories or countries", http.StatusOK},
		{"none", `{"special_ad_categories":[]}`, "other special ad categories or countries", http.StatusOK},
		{"unreadable", `{"special_ad_categories":"HOUSING"}`, "were not lists", http.StatusOK},
		{"read fails", `{"error":{"message":"denied","code":200}}`, "could not be read, so nothing was created", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var writes []string
			srv := specialAdCategoryServer(t, &mu, &writes, tc.campaign, tc.status)
			in := metaFieldInput()
			in.GeoTargets = []string{"US", "CA"}
			in.SpecialAdCategories = []string{"EMPLOYMENT", "HOUSING"}
			in.ReconcileByName = true
			res, err := biddingClient(srv.URL, 0).CreateCampaign(context.Background(), in)
			mu.Lock()
			defer mu.Unlock()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("CreateCampaign: %v", err)
				}
				for _, p := range writes {
					if strings.HasSuffix(p, "/campaigns") {
						t.Fatalf("a reused campaign must not be re-created: %v", writes)
					}
				}
				return
			}
			if res != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCampaign = %+v, %v; want an error containing %q", res, err, tc.want)
			}
			if len(writes) != 0 {
				t.Fatalf("writes = %v, want none", writes)
			}
		})
	}
}

// specialAdCategoryServer answers a create's requests and records its writes. Audience 901 is a
// lookalike of the account, 902 a list Meta does not allow in a category, 903 one it does and 904 one
// it says nothing about, region 3847 is in Canada, and campaign is the reused campaign's read.
func specialAdCategoryServer(t *testing.T, mu *sync.Mutex, writes *[]string, campaign string, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method != http.MethodGet:
			mu.Lock()
			*writes = append(*writes, r.URL.Path)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"id":"120200000000456"}`)
		case r.URL.Path == "/901":
			_, _ = io.WriteString(w, `{"id":"901","account_id":"777","subtype":"LOOKALIKE"}`)
		case r.URL.Path == "/902":
			_, _ = io.WriteString(w, `{"id":"902","account_id":"777","subtype":"CUSTOM","is_eligible_for_sac_campaigns":false}`)
		case r.URL.Path == "/903":
			_, _ = io.WriteString(w, `{"id":"903","account_id":"777","subtype":"CUSTOM","is_eligible_for_sac_campaigns":true}`)
		case r.URL.Path == "/904":
			_, _ = io.WriteString(w, `{"id":"904","account_id":"777","subtype":"CUSTOM"}`)
		case r.URL.Path == "/search":
			_, _ = io.WriteString(w, `{"data":{"regions":{"3847":{"key":"3847","type":"region","country_code":"CA"}}}}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"data":[{"id":"120100000000123","status":"PAUSED","objective":"OUTCOME_TRAFFIC"}]}`)
		case r.URL.Path == "/120100000000123/adsets":
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.URL.Path == "/120100000000123":
			w.WriteHeader(status)
			_, _ = io.WriteString(w, campaign)
		default:
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}
