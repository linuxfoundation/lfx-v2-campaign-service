// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

const readyEstimate = `{"data":[{"estimate_ready":true,"estimate_mau_lower_bound":1200,"estimate_mau_upper_bound":1400}]}`

// estimateServer answers every read and write of a create, and the estimate with answer.
type estimateServer struct {
	*httptest.Server
	mu       sync.Mutex
	adSet    map[string]any // the create's ad set body
	estimate []url.Values   // the query of each estimate
	reads    []string       // every other targeting read
	posts    int
}

// sentRequests is what an estimateServer has received.
type sentRequests struct {
	adSet    map[string]any
	estimate []url.Values
	reads    []string
	posts    int
}

func (es *estimateServer) sent() sentRequests {
	es.mu.Lock()
	defer es.mu.Unlock()
	return sentRequests{adSet: es.adSet, estimate: slices.Clone(es.estimate), reads: slices.Clone(es.reads), posts: es.posts}
}

func newEstimateServer(t *testing.T, status int, answer string) *estimateServer {
	t.Helper()
	es := &estimateServer{}
	es.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		es.mu.Lock()
		defer es.mu.Unlock()
		q, body := r.URL.Query(), ""
		if r.Method == http.MethodPost {
			es.posts++
			switch {
			case strings.HasSuffix(r.URL.Path, "/adsets"):
				es.adSet = decodeBody(t, r)
				body = `{"id":"120200000000456"}`
			case strings.HasSuffix(r.URL.Path, "/campaigns"):
				body = `{"id":"120100000000123"}`
			default:
				body = `{"id":"900"}`
			}
			_, _ = io.WriteString(w, body)
			return
		}
		switch {
		case r.URL.Path == "/act_777/delivery_estimate":
			es.estimate = append(es.estimate, q)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, answer)
			return
		case r.URL.Path == "/act_777":
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
			return
		case r.URL.Path == "/act_777/publisher_block_lists":
			body = `{"data":[{"id":"111","name":"Gambling sites"}]}`
		case r.URL.Path == "/act_777/targetingvalidation":
			body = `{"data":[{"id":"11","type":"behaviors","valid":true},{"id":"21","type":"work_positions","valid":true}]}`
		case q.Get("type") == "adinterestvalid":
			body = `{"data":[{"id":"6003","valid":true}]}`
		case q.Get("type") == "adgeolocationmeta":
			body = `{"data":{"regions":{"3847":{"key":"3847","type":"region","country_code":"US"}},
				"cities":{"777934":{"key":"777934","type":"city","country_code":"GB","region_id":"44"}},
				"zips":{"FR:75001":{"key":"FR:75001","type":"zip","country_code":"FR","region_id":"55","primary_city_id":"66"}}}}`
		case r.URL.Path == "/555":
			body = `{"id":"555","page":{"id":"987654321"},"status":"ACTIVE"}`
		case r.URL.Path == "/222":
			body = `{"id":"222","account_id":"777","subtype":"CUSTOM"}`
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		es.reads = append(es.reads, r.URL.String())
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(es.Close)
	return es
}

// The estimate is asked for exactly what the create sends: the same validation reads, then the same
// targeting, optimization goal and promoted object. Nothing is written.
func TestEstimateAudience_AsksForWhatTheCreateSends(t *testing.T) {
	on, off, age := true, false, 25
	for name, edit := range map[string]func(*CampaignInput){
		"defaults":          func(*CampaignInput) {},
		"no place":          func(in *CampaignInput) { in.GeoTargets = nil },
		"dropped countries": func(in *CampaignInput) { in.GeoTargets = []string{"us", "IR", "SG", "zz", "CA", "US"} },
		"awareness":         func(in *CampaignInput) { in.Objective = "awareness" },
		"engagement":        func(in *CampaignInput) { in.Objective = "engagement" },
		"leads":             func(in *CampaignInput) { in.Objective, in.PixelID = "leads", "4242" },
		"conversions": func(in *CampaignInput) {
			in.Objective, in.PixelID, in.ConversionEvent = "conversions", "4242", "PURCHASE"
		},
		"purchase value": func(in *CampaignInput) {
			in.Objective, in.PixelID, in.OptimizationGoal = "conversions", "4242", "VALUE"
		},
		"website leads": func(in *CampaignInput) {
			in.Objective, in.PixelID, in.ConversionEvent = "leads", " 4242 ", "lead"
		},
		"custom conversion on conversions": func(in *CampaignInput) { in.Objective, in.CustomConversionID = "conversions", " 7788 " },
		"custom conversion on leads":       func(in *CampaignInput) { in.Objective, in.CustomConversionID = "leads", "7788" },
		"lead form":                        func(in *CampaignInput) { in.Objective, in.LeadFormID = "leads", "555" },
		"phone call":                       func(in *CampaignInput) { in.Objective, in.CallPhoneNumber = "leads", "+14155550100" },
		"phone call in Stories and Reels": func(in *CampaignInput) {
			in.Objective, in.CallPhoneNumber, in.Targeting = "leads", "+14155550100", &AudienceTargeting{AgeMin: &age}
			in.Placements = Placement{Stories: &on, Reels: &on}
		},
		"optimization goal": func(in *CampaignInput) { in.OptimizationGoal = "LANDING_PAGE_VIEWS" },
		"traffic reach":     func(in *CampaignInput) { in.OptimizationGoal = "REACH" },
		"ad recall":         func(in *CampaignInput) { in.Objective, in.OptimizationGoal = "awareness", "AD_RECALL_LIFT" },
		"quality lead": func(in *CampaignInput) {
			in.Objective, in.LeadFormID, in.OptimizationGoal = "leads", "555", "QUALITY_LEAD"
		},
		"placements": func(in *CampaignInput) {
			in.Placements = Placement{FacebookFeed: &off, InstagramFeed: &on, Stories: &on, Reels: &on}
		},
		"advantage placements": func(in *CampaignInput) { in.Placements = Placement{Automatic: true} },
		"more placements":      func(in *CampaignInput) { in.Placements.MorePlacements = allMorePlacements() },
		"advantage audience":   func(in *CampaignInput) { in.Targeting = &AudienceTargeting{AdvantageAudience: &on} },
		"audience": func(in *CampaignInput) {
			in.Targeting = &AudienceTargeting{AgeMin: &age, Genders: []string{"female"}, ExcludedCustomAudiences: []string{"222"},
				Locales: []int{6}, DevicePlatforms: []string{"mobile"}, Interests: []string{"6003"},
				Narrow: []DetailedTargetingGroup{{Behaviors: []string{"11"}, WorkPositions: []string{"21"}}}}
		},
		"places only": func(in *CampaignInput) {
			in.GeoTargets, in.DSABeneficiary, in.DSAPayor = nil, "LF", "LF"
			in.Targeting = &AudienceTargeting{Regions: []string{"3847"}, Cities: []string{"777934"}, Zips: []string{"FR:75001"},
				CityRadius: &CityRadius{Distance: 20, Unit: "mile"}}
		},
		"excluded region": func(in *CampaignInput) { in.Targeting = &AudienceTargeting{ExcludedRegions: []string{"3847"}} },
		"brand safety": func(in *CampaignInput) {
			in.BrandSafety = &BrandSafety{ExcludedPublisherListIDs: []string{"111"}, ContentFilterLevels: []string{"FACEBOOK_STRICT"}}
		},
		"special ad category": func(in *CampaignInput) { in.SpecialAdCategories = []string{"EMPLOYMENT"} },
		"operating system on conversions": func(in *CampaignInput) {
			in.Objective, in.PixelID, in.Targeting = "conversions", "4242", &AudienceTargeting{UserOS: []string{"iOS"}}
		},
		"operating system in a special ad category": func(in *CampaignInput) {
			in.Objective, in.PixelID, in.Targeting = "conversions", "4242", &AudienceTargeting{UserOS: []string{"iOS"}}
			in.SpecialAdCategories = []string{"EMPLOYMENT"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := metaFieldInput()
			edit(&in)
			created := newEstimateServer(t, http.StatusOK, readyEstimate)
			if _, err := biddingClient(created.URL, 100).CreateCampaign(context.Background(), in); err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			q, err := PrepareAudienceEstimate(in, "987654321")
			if err != nil {
				t.Fatalf("PrepareAudienceEstimate: %v", err)
			}
			es := newEstimateServer(t, http.StatusOK, readyEstimate)
			est, err := biddingClient(es.URL, 100).EstimateAudience(context.Background(), q)
			if err != nil || est.Status != AudienceEstimateAvailable || est.Lower != 1200 || est.Upper != 1400 {
				t.Fatalf("EstimateAudience = %+v, %v", est, err)
			}
			create, sent := created.sent(), es.sent()
			if sent.posts != 0 || len(sent.estimate) != 1 {
				t.Fatalf("%d writes and %d estimates, want 0 and 1", sent.posts, len(sent.estimate))
			}
			if !slices.Equal(sent.reads, create.reads) {
				t.Errorf("reads = %v, want the create's %v", sent.reads, create.reads)
			}
			got := sent.estimate[0]
			if got.Get("fields") != audienceEstimateFields || got.Get("optimization_goal") != create.adSet["optimization_goal"] {
				t.Errorf("query = %v, want the create's goal %v", got, create.adSet["optimization_goal"])
			}
			for param, key := range map[string]string{"targeting_spec": "targeting", "promoted_object": "promoted_object"} {
				var v any
				if s := got.Get(param); s != "" {
					if err := json.Unmarshal([]byte(s), &v); err != nil {
						t.Fatalf("%s: %v", param, err)
					}
				}
				if !reflect.DeepEqual(v, create.adSet[key]) {
					t.Errorf("%s = %v\nwant the create's %v", param, v, create.adSet[key])
				}
			}
			geo, _ := create.adSet["targeting"].(map[string]any)["geo_locations"].(map[string]any)
			var countries []string
			for _, c := range anySlice(geo["countries"]) {
				countries = append(countries, c.(string))
			}
			if !slices.Equal(est.Countries, countries) {
				t.Errorf("Countries = %v, want %v", est.Countries, countries)
			}
		})
	}
}

func anySlice(v any) []any { s, _ := v.([]any); return s }

// What the create refuses before any request is refused here with the same sentence.
func TestPrepareAudienceEstimate_RefusesInTheCreatesWords(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
	}))
	defer srv.Close()
	young := 12
	for name, edit := range map[string]func(*CampaignInput){
		"right column, awareness": func(in *CampaignInput) {
			in.Objective, in.Placements.FacebookRightColumn = "awareness", new(true)
		},
		"in-stream, conversions": func(in *CampaignInput) {
			in.Objective, in.PixelID, in.Placements.FacebookInstreamVideo = "conversions", "4242", new(true)
		},
		"objective":                    func(in *CampaignInput) { in.Objective = "fame" },
		"no usable country":            func(in *CampaignInput) { in.GeoTargets = []string{"IR"} },
		"regulated only":               func(in *CampaignInput) { in.GeoTargets = []string{"SG"} },
		"age":                          func(in *CampaignInput) { in.Targeting = &AudienceTargeting{AgeMin: &young} },
		"conversions no pixel":         func(in *CampaignInput) { in.Objective = "conversions" },
		"website leads no pixel":       func(in *CampaignInput) { in.Objective, in.ConversionEvent = "leads", "LEAD" },
		"phone call on traffic":        func(in *CampaignInput) { in.CallPhoneNumber = "+14155550100" },
		"phone call abroad":            func(in *CampaignInput) { in.Objective, in.CallPhoneNumber = "leads", "+4930123456" },
		"custom conversion on traffic": func(in *CampaignInput) { in.CustomConversionID = "7788" },
		"custom conversion and a pixel": func(in *CampaignInput) {
			in.Objective, in.CustomConversionID, in.PixelID = "conversions", "7788", "4242"
		},
		"optimization goal": func(in *CampaignInput) { in.OptimizationGoal = "FAME" },
		"special ad category": func(in *CampaignInput) {
			in.SpecialAdCategories, in.Targeting = []string{"EMPLOYMENT"}, &AudienceTargeting{Genders: []string{"male"}}
		},
		"brand safety": func(in *CampaignInput) { in.BrandSafety = &BrandSafety{ContentFilterLevels: []string{"x"}} },
	} {
		in := metaFieldInput()
		edit(&in)
		_, cerr := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
		_, err := PrepareAudienceEstimate(in, "987654321")
		if cerr == nil || err == nil || err.Error() != cerr.Error() {
			t.Errorf("%s: refusal = %v, want the create's %v", name, err, cerr)
		}
		if _, ok := domain.AsPreflightRefusal(err); !ok {
			t.Errorf("%s: %v is not a PreflightRefusal", name, err)
		}
	}
	if _, err := PrepareAudienceEstimate(metaFieldInput(), "not-a-page"); err == nil {
		t.Error("a malformed page id was accepted")
	}
}

// A refusal of a validation read stops before the estimate.
func TestEstimateAudience_ReadRefusalAsksForNoEstimate(t *testing.T) {
	es := newEstimateServer(t, http.StatusOK, readyEstimate)
	in := metaFieldInput()
	in.BrandSafety = &BrandSafety{ExcludedPublisherListIDs: []string{"999"}}
	q, err := PrepareAudienceEstimate(in, "987654321")
	if err != nil {
		t.Fatal(err)
	}
	_, err = biddingClient(es.URL, 100).EstimateAudience(context.Background(), q)
	if _, ok := domain.AsPreflightRefusal(err); !ok || len(es.sent().estimate) != 0 {
		t.Errorf("err = %v with %d estimates, want a refusal and none", err, len(es.sent().estimate))
	}
}

func TestEstimateAudience_Answers(t *testing.T) {
	row := func(fields string) string { return `{"data":[{` + fields + `}]}` }
	for _, tc := range []struct {
		name, body string
		status     int
		want       AudienceEstimateStatus // empty: an error
	}{
		{"zero lower bound", row(`"estimate_ready":true,"estimate_mau_lower_bound":0,"estimate_mau_upper_bound":1000`), 200, AudienceEstimateAvailable},
		{"not ready", row(`"estimate_ready":false`), 200, AudienceEstimateNotReady},
		{"not ready with bounds", row(`"estimate_ready":false,"estimate_mau_lower_bound":0,"estimate_mau_upper_bound":0`), 200, AudienceEstimateNotReady},
		{"ready, both 0", row(`"estimate_ready":true,"estimate_mau_lower_bound":0,"estimate_mau_upper_bound":0`), 200, AudienceEstimateUnavailable},
		{"ready, both -1", row(`"estimate_ready":true,"estimate_mau_lower_bound":-1,"estimate_mau_upper_bound":-1`), 200, AudienceEstimateUnavailable},
		{"no estimate_ready", row(`"estimate_mau_lower_bound":1,"estimate_mau_upper_bound":2`), 200, ""},
		{"no lower bound", row(`"estimate_ready":true,"estimate_mau_upper_bound":2`), 200, ""},
		{"null upper bound", row(`"estimate_ready":true,"estimate_mau_lower_bound":1,"estimate_mau_upper_bound":null`), 200, ""},
		{"negative lower bound", row(`"estimate_ready":true,"estimate_mau_lower_bound":-1,"estimate_mau_upper_bound":2`), 200, ""},
		{"inverted bounds", row(`"estimate_ready":true,"estimate_mau_lower_bound":3,"estimate_mau_upper_bound":2`), 200, ""},
		{"a bound as text", row(`"estimate_ready":true,"estimate_mau_lower_bound":"many","estimate_mau_upper_bound":2`), 200, ""},
		{"repeated key", row(`"estimate_ready":false,"estimate_ready":true,"estimate_mau_lower_bound":1,"estimate_mau_upper_bound":2`), 200, ""},
		{"repeated key, cased", row(`"estimate_ready":true,"estimate_mau_lower_bound":1,"Estimate_Mau_Lower_Bound":9,"estimate_mau_upper_bound":20`), 200, ""},
		{"no rows", `{"data":[]}`, 200, ""},
		{"two rows", `{"data":[{"estimate_ready":false},{"estimate_ready":false}]}`, 200, ""},
		{"no data", `{}`, 200, ""},
		{"upstream refusal", `{"error":{"message":"Invalid parameter","type":"OAuthException","code":100}}`, 400, ""},
		{"upstream failure", `{"error":{"message":"An unknown error occurred","type":"OAuthException","code":1}}`, 500, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			es := newEstimateServer(t, tc.status, tc.body)
			q, err := PrepareAudienceEstimate(metaFieldInput(), "987654321")
			if err != nil {
				t.Fatal(err)
			}
			est, err := biddingClient(es.URL, 100).EstimateAudience(context.Background(), q)
			if tc.want == "" {
				if err == nil || est != nil {
					t.Fatalf("= %+v, %v; want an error", est, err)
				}
				if _, refused := domain.AsPreflightRefusal(err); refused {
					t.Errorf("%v is a refusal; a bad answer is not the caller's fault", err)
				}
				if strings.Contains(err.Error(), "targeting_spec") {
					t.Errorf("%v quotes the targeting", err)
				}
				return
			}
			if err != nil || est.Status != tc.want {
				t.Fatalf("= %+v, %v; want %s", est, err, tc.want)
			}
			if tc.want != AudienceEstimateAvailable && (est.Lower != 0 || est.Upper != 0) {
				t.Errorf("%s carries bounds: %+v", tc.want, est)
			}
		})
	}
}

// A connection that is refused, or dropped after sending, fails without quoting the targeting, and
// stays classifiable.
func TestEstimateAudience_ConnectionFailureHidesTheTargeting(t *testing.T) {
	dropped := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	defer dropped.Close()
	refused := httptest.NewServer(http.NotFoundHandler())
	refused.Close()
	for name, tc := range map[string]struct {
		url     string
		preSend bool
	}{"refused": {refused.URL, true}, "dropped": {dropped.URL, false}} {
		q, err := PrepareAudienceEstimate(metaFieldInput(), "987654321")
		if err != nil {
			t.Fatal(err)
		}
		est, err := biddingClient(tc.url, 100).EstimateAudience(context.Background(), q)
		if err == nil || est != nil {
			t.Fatalf("%s: = %+v, %v; want an error", name, est, err)
		}
		if msg := err.Error(); strings.Contains(msg, "targeting") || strings.Contains(msg, "geo_locations") || strings.Contains(msg, "?") {
			t.Errorf("%s: %q quotes the query", name, msg)
		}
		if got := isPreSendDialError(err); got != tc.preSend {
			t.Errorf("%s: isPreSendDialError = %v, want %v", name, got, tc.preSend)
		}
		var te *transportError
		if got := errors.As(err, &te); got == tc.preSend {
			t.Errorf("%s: transportError in the chain = %v, want %v", name, got, !tc.preSend)
		}
	}
}
