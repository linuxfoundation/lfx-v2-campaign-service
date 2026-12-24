// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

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
)

// adSetsServer answers a whole create and the status cascade. It numbers the objects it makes, and
// answers the nth POST to an edge with fail["<edge> <n>"] instead when that is set.
type adSetsServer struct {
	*httptest.Server
	mu    sync.Mutex
	log   []string // "POST adsets", "GET /act_777", …
	posts map[string][]map[string]any
	fail  map[string]string // "<status> <body>"
	ads   map[string]string // GET /{ad set}/ads answers
	on    func(call string) // called with "<edge> <n>" before that POST is answered
}

func newAdSetsServer(t *testing.T, fail map[string]string) *adSetsServer {
	t.Helper()
	s := &adSetsServer{posts: map[string][]map[string]any{}, fail: fail, ads: map[string]string{}}
	base := map[string]int{"campaigns": 100, "adsets": 200, "adcreatives": 300, "ads": 400, "advideos": 500}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			s.log = append(s.log, "GET "+r.URL.Path)
			switch id := strings.TrimPrefix(r.URL.Path, "/"); {
			case strings.HasSuffix(id, "/ads"):
				answer, ok := s.ads[strings.TrimSuffix(id, "/ads")]
				if !ok {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_, _ = io.WriteString(w, answer)
			case r.URL.Query().Get("type") == "adgeolocationmeta":
				_, _ = io.WriteString(w, `{"data":{"regions":{"3847":{"key":"3847","type":"region","country_code":"US"}}}}`)
			case strings.HasSuffix(id, "/thumbnails"):
				_, _ = io.WriteString(w, `{"data":[{"uri":"https://scontent.example/t.jpg","is_preferred":true}]}`)
			case r.URL.Query().Get("fields") == "status":
				_, _ = io.WriteString(w, `{"id":"`+id+`","status":{"video_status":"ready"}}`)
			case id == "act_777":
				_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
			case id == "5550001":
				_, _ = io.WriteString(w, activeFormOfThePage)
			case id == "999":
				_, _ = io.WriteString(w, `{"id":"999","account_id":"888","subtype":"CUSTOM"}`) // another account's
			default:
				_, _ = io.WriteString(w, `{"id":"`+id+`","account_id":"777","subtype":"CUSTOM"}`)
			}
			return
		}
		edge := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		s.log = append(s.log, "POST "+edge)
		var sent map[string]any
		if edge != "advideos" && edge != "adimages" { // a multipart upload
			sent = decodeBody(t, r)
		}
		s.posts[edge] = append(s.posts[edge], sent)
		n := len(s.posts[edge])
		if s.on != nil {
			s.on(fmt.Sprintf("%s %d", edge, n))
		}
		if f, ok := s.fail[fmt.Sprintf("%s %d", edge, n)]; ok {
			var status int
			_, _ = fmt.Sscan(f, &status)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, f[strings.Index(f, " ")+1:])
			return
		}
		if edge == "adimages" {
			_, _ = fmt.Fprintf(w, `{"images":{"creative":{"hash":"hash%d"}}}`, n)
			return
		}
		if start, create := base[edge]; create {
			_, _ = fmt.Fprintf(w, `{"id":"%d"}`, start+n)
			return
		}
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	t.Cleanup(s.Close)
	return s
}

// bodies returns the bodies POSTed to an edge so far.
func (s *adSetsServer) bodies(edge string) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.posts[edge]...)
}

func (s *adSetsServer) sent(prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, l := range s.log {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return out
}

func adSetAge(v int) *int { return &v }

func adSetsInput(n int) CampaignInput {
	in := metaFieldInput()
	in.Budget, in.GeoTargets = 0, nil
	in.Variants = []AdVariant{{PrimaryText: "Join us", Headline: "KubeCon 2026"}, {PrimaryText: "See you", Headline: "KubeCon again"}}
	geos := []string{"US", "GB", "IN", "JP", "AU"}
	for i := 0; i < n; i++ {
		in.AdSets = append(in.AdSets, AdSetInput{Name: fmt.Sprintf("Audience %d", i+1), Budget: float64(10 * (i + 1)), GeoTargets: geos[i : i+1]})
	}
	return in
}

// Two and five ad sets: each body carries its own name, budget and audience and is otherwise the body
// of a create with one, every ad set exists before the first creative, each creative is made once, and
// one ad per ad set carries it.
func TestCreateCampaign_SeveralAdSets(t *testing.T) {
	single := newAdSetsServer(t, nil)
	in := adSetsInput(0)
	in.Budget, in.GeoTargets = 10, []string{"US"}
	if _, err := biddingClient(single.URL, 100).CreateCampaign(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{2, 5} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			s := newAdSetsServer(t, nil)
			in := adSetsInput(n)
			in.AdSets[1].Targeting = &AudienceTargeting{AgeMin: adSetAge(30), AgeMax: adSetAge(50)}
			r, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			for i, body := range s.bodies("adsets") {
				if body["name"] != in.AdSets[i].Name || body["daily_budget"] != float64(1000*(i+1)) || body["status"] != "PAUSED" || body["campaign_id"] != "101" {
					t.Errorf("ad set %d: %v", i+1, body)
				}
				geo := body["targeting"].(map[string]any)["geo_locations"].(map[string]any)["countries"]
				if !reflect.DeepEqual(geo, []any{in.AdSets[i].GeoTargets[0]}) {
					t.Errorf("ad set %d countries = %v", i+1, geo)
				}
				if age := body["targeting"].(map[string]any)["age_min"]; (i == 1) != (age == float64(30)) {
					t.Errorf("ad set %d age_min = %v", i+1, age)
				}
			}
			first, want := s.bodies("adsets")[0], single.bodies("adsets")[0]
			delete(first, "name")
			want["campaign_id"] = "101"
			for k, v := range want {
				if k != "name" && !reflect.DeepEqual(first[k], v) {
					t.Errorf("ad set 1 %s = %v, a create with one sends %v", k, first[k], v)
				}
			}
			order := "POST campaigns" + strings.Repeat(",POST adsets", n) + strings.Repeat(",POST adcreatives"+strings.Repeat(",POST ads", n), 2)
			if got := strings.Join(s.sent("POST"), ","); got != order {
				t.Errorf("requests = %s, want %s", got, order)
			}
			for i, ad := range s.bodies("ads") {
				if ad["adset_id"] != fmt.Sprint(201+i%n) || ad["creative"].(map[string]any)["creative_id"] != fmt.Sprint(301+i/n) || ad["status"] != "PAUSED" {
					t.Errorf("ad %d = %v", i, ad)
				}
			}
			if r.AdSetID != "" || r.AdSetName != "" || len(r.AdSets) != n || r.AdSets[1] != (AdSetResult{AdSetID: "202", Name: "Audience 2", Budget: 20}) {
				t.Errorf("result ad sets: id %q name %q %+v", r.AdSetID, r.AdSetName, r.AdSets)
			}
			if r.AdCount != 2*n || len(r.Ads) != 2*n || r.Ads[n].AdSetID != "201" || r.Ads[n].Variant != 2 || !r.BidApplied {
				t.Errorf("result ads: count %d, %+v", r.AdCount, r.Ads)
			}
			// Named as a campaign with one ad set for all the countries would be.
			all := in
			all.GeoTargets = []string{"US", "GB", "IN", "JP", "AU"}[:n]
			if want := buildCampaignName(all, all.GeoTargets); r.CampaignName != want {
				t.Errorf("campaign name %q, want %q", r.CampaignName, want)
			}
		})
	}
}

// The second ad set fails: the create stops before any creative, and the partial names what exists.
func TestCreateCampaign_SeveralAdSets_SecondFails(t *testing.T) {
	for name, tc := range map[string]struct {
		answer      string
		unconfirmed bool
	}{
		"refused":       {`400 {"error":{"message":"bad","code":100}}`, false},
		"server error":  {`500 {"error":{"message":"oops","code":2}}`, true},
		"no id":         {`200 {}`, true},
		"unreadable id": {`200 {"id":"12/34"}`, true},
		"two ids":       {`200 {"id":"202","id":"999"}`, true},
		"two id cases":  {`200 {"id":"202","ID":"999"}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAdSetsServer(t, map[string]string{"adsets 2": tc.answer})
			r, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), adSetsInput(3))
			if err == nil || r == nil {
				t.Fatalf("result %v, error %v", r, err)
			}
			if got := strings.Contains(err.Error(), "UNCONFIRMED"); got != tc.unconfirmed {
				t.Errorf("error = %v", err)
			}
			if !strings.Contains(err.Error(), "ad set 2 of 3") || !strings.Contains(err.Error(), "already created, PAUSED: 201") {
				t.Errorf("error does not say what exists: %v", err)
			}
			if !strings.Contains(err.Error(), `"Audience 2"`) {
				t.Errorf("error does not name the ad set at risk: %v", err)
			}
			if r.CampaignID != "101" || r.AdSetID != "" || len(r.AdSets) != 1 || r.AdSets[0].AdSetID != "201" || r.AdCount != 0 || r.BidApplied {
				t.Errorf("partial = %+v", r)
			}
			if got := s.sent("POST"); len(got) != 3 {
				t.Errorf("requests after the failure: %v", got)
			}
		})
	}
}

// A failed creative or ad is a Step and the rest go on.
func TestCreateCampaign_SeveralAdSets_AdFailures(t *testing.T) {
	refused := `400 {"error":{"message":"bad","code":100}}`
	for name, tc := range map[string]struct {
		fail  map[string]string
		count int
		step  string
	}{
		"ad refused":       {map[string]string{"ads 2": refused}, 3, "Ad 1 failed in ad set 202 (creative: 301)"},
		"ad unclear":       {map[string]string{"ads 2": `500 {}`}, 3, "UNCONFIRMED for variant 1 in ad set 202"},
		"creative refused": {map[string]string{"adcreatives 1": refused}, 2, "Ad 1 failed"},
		// The closing line must not ask for new ads when the unclear ones may exist.
		"every ad unclear": {map[string]string{"ads 1": `500 {}`, "ads 2": `500 {}`, "ads 3": `500 {}`, "ads 4": `500 {}`}, 0, "check Meta Ads Manager for ads that may exist before creating any"},
		"unused creative":  {map[string]string{"ads 1": refused, "ads 2": refused}, 2, "Orphaned creative of variant 1: 301"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAdSetsServer(t, tc.fail)
			r, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), adSetsInput(2))
			if err != nil || r.AdCount != tc.count || len(r.Ads) != tc.count || !anyStepContains(r.Steps, tc.step) {
				t.Fatalf("err %v, count %d, steps %v", err, r.AdCount, r.Steps)
			}
		})
	}
}

// A create cut short while it makes ads returns an error and a partial that names everything made so far.
func TestCreateCampaign_SeveralAdSets_CutShort(t *testing.T) {
	for call, wantErr := range map[string]string{"ads 2": "while creating ad 1 in ad set 202", "adcreatives 2": "while creating the creative of variant 2"} {
		t.Run(call, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := newAdSetsServer(t, map[string]string{call: `500 {}`})
			s.on = func(got string) {
				if got == call {
					cancel()
				}
			}
			var sleeps int32
			in := adSetsInput(2)
			in.Variants[0] = videoVariant("Keynote")
			r, err := videoClient(s.URL, &sleeps).CreateCampaign(ctx, in)
			if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), wantErr) || r == nil {
				t.Fatalf("result %v, error %v", r, err)
			}
			if len(r.AdSets) != 2 || r.AdCount == 0 || len(r.Ads) != r.AdCount || r.Ads[0].AdSetID != "201" || r.Ads[0].VideoID != "501" || len(r.VideoIDs) != 1 || r.BidApplied {
				t.Errorf("partial = %+v", r)
			}
		})
	}
}

// A video that cannot be uploaded costs its own ads only.
func TestCreateCampaign_SeveralAdSets_VideoFails(t *testing.T) {
	s := newAdSetsServer(t, map[string]string{"advideos 1": `400 {"error":{"message":"bad","code":100}}`})
	var sleeps int32
	in := adSetsInput(2)
	in.Variants[0] = videoVariant("Keynote")
	r, err := videoClient(s.URL, &sleeps).CreateCampaign(context.Background(), in)
	if err != nil || r.AdCount != 2 || r.Ads[0].Variant != 2 || r.Ads[1].AdSetID != "202" || !anyStepContains(r.Steps, "Ad 1 failed") {
		t.Fatalf("result %+v, error %v", r, err)
	}
}

// Meta gets the name as sent; what is stored of it carries no pasted secret.
func TestCreateCampaign_SeveralAdSets_StoredNameIsRedacted(t *testing.T) {
	const name = "https://x.example/?token=hunter2"
	for call, answer := range map[string]string{"": "", "adsets 2": `200 {"id":"12/34"}`} {
		s := newAdSetsServer(t, map[string]string{call: answer})
		in := adSetsInput(2)
		in.AdSets[0].Name, in.AdSets[1].Name = name, name+"b"
		r, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), in)
		if r == nil || (err != nil) != (call != "") {
			t.Fatalf("result %v, error %v", r, err)
		}
		raw, _ := json.Marshal(r)
		if stored := string(raw) + fmt.Sprint(err); strings.Contains(stored, "hunter2") {
			t.Errorf("stored text holds the secret: %s", stored)
		}
		if got := s.bodies("adsets")[0]["name"]; got != name {
			t.Errorf("name sent = %v", got)
		}
	}
}

// Every per-ad-set check runs for the last entry too, names it, and stops the create before any write.
func TestCreateCampaign_SeveralAdSets_ChecksEveryEntry(t *testing.T) {
	ids := func(s ...string) *AudienceTargeting { return &AudienceTargeting{CustomAudiences: s} }
	for name, tc := range map[string]struct {
		edit func(*CampaignInput)
		want string
	}{
		"geo":              {func(in *CampaignInput) { in.AdSets[1].GeoTargets = []string{"XX"} }, "no usable geo targets"},
		"targeting":        {func(in *CampaignInput) { in.AdSets[1].Targeting = &AudienceTargeting{AgeMin: adSetAge(5)} }, "targeting"},
		"EU disclosures":   {func(in *CampaignInput) { in.AdSets[1].GeoTargets = []string{"DE"} }, "EU DSA disclosures are required"},
		"audience read":    {func(in *CampaignInput) { in.AdSets[1].Targeting = ids("999") }, "999"},
		"budget precision": {func(in *CampaignInput) { in.AdSets[1].Budget = 1.234 }, "finer than"},
		"cost cap":         {func(in *CampaignInput) { v := 9.0; in.CostCap, in.AdSets[1].Budget = &v, 8 }, "costCap"},
		"bid cap":          {func(in *CampaignInput) { in.BidCap, in.AdSets[1].Budget = 2, 9 }, "at least 5 times the bid"},
		"special ad category": {func(in *CampaignInput) {
			in.SpecialAdCategories = []string{"EMPLOYMENT"}
			in.AdSets[1].Targeting = &AudienceTargeting{AgeMin: adSetAge(30)}
		}, "special"},
		"user os": {func(in *CampaignInput) {
			in.AdSets[1].Targeting = &AudienceTargeting{UserOS: []string{"iOS"}, DevicePlatforms: []string{"desktop"}}
		}, "userOs targets mobile operating systems"},
		"device placements": {func(in *CampaignInput) {
			in.Placements.AudienceNetwork = boolPtr(true)
			in.AdSets[1].Targeting = &AudienceTargeting{DevicePlatforms: []string{"desktop"}}
		}, "cannot serve the audienceNetwork placement"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAdSetsServer(t, nil)
			in := adSetsInput(2)
			tc.edit(&in)
			r, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), in)
			if err == nil || r != nil || !strings.Contains(err.Error(), "metaConfig.adSets entry 2: ") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("result %v, error %v", r, err)
			}
			if got := s.sent("POST"); len(got) != 0 {
				t.Errorf("writes: %v", got)
			}
		})
	}
}

// The special ad category is declared for the places of every ad set, a region's parent country included.
func TestCreateCampaign_SeveralAdSets_SpecialAdCategoryCountries(t *testing.T) {
	s := newAdSetsServer(t, nil)
	in := adSetsInput(2)
	in.SpecialAdCategories = []string{"HOUSING"}
	in.AdSets[0].GeoTargets = []string{"GB"}
	in.AdSets[1].GeoTargets, in.AdSets[1].Targeting = nil, &AudienceTargeting{Regions: []string{"3847"}}
	if _, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if got := s.bodies("campaigns")[0]["special_ad_category_country"]; !reflect.DeepEqual(got, []any{"GB", "US"}) {
		t.Errorf("countries = %v", got)
	}
}

func TestNormalizeAdSets(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*CampaignInput)
		want string
	}{
		"two":              {func(*CampaignInput) {}, ""},
		"one":              {func(in *CampaignInput) { in.AdSets = in.AdSets[:1] }, "holds 1 ad sets"},
		"six":              {func(in *CampaignInput) { in.AdSets = make([]AdSetInput, 6) }, "holds 6 ad sets"},
		"budget":           {func(in *CampaignInput) { in.Budget = 5 }, "metaConfig.budget: cannot be combined"},
		"geoTargets":       {func(in *CampaignInput) { in.GeoTargets = []string{"US"} }, "metaConfig.geoTargets: cannot be combined"},
		"targeting":        {func(in *CampaignInput) { in.Targeting = &AudienceTargeting{} }, "metaConfig.targeting: cannot be combined"},
		"carousel":         {func(in *CampaignInput) { in.Format = "Carousel" }, "needs format"},
		"boost":            {func(in *CampaignInput) { in.Format = FormatBoost }, "needs format"},
		"dynamic creative": {func(in *CampaignInput) { in.DynamicCreative = &DynamicCreative{} }, "dynamicCreative"},
		"reconcile":        {func(in *CampaignInput) { in.ReconcileByName = true }, "reconciled by name"},
		"blank name":       {func(in *CampaignInput) { in.AdSets[1].Name = "  " }, "entry 2: name: is required"},
		"long name":        {func(in *CampaignInput) { in.AdSets[1].Name = strings.Repeat("é", 101) }, "entry 2: name: is 101 characters"},
		"control":          {func(in *CampaignInput) { in.AdSets[1].Name = "a\nb" }, "entry 2: name: contains"},
		"same name":        {func(in *CampaignInput) { in.AdSets[1].Name = " AUDIENCE 1 " }, "entry 2: name: is the same as entry 1's"},
		"no budget":        {func(in *CampaignInput) { in.AdSets[1].Budget = 0 }, "entry 2: budget: must be a positive number"},
	} {
		in := adSetsInput(2)
		tc.edit(&in)
		_, err := NormalizeAdSets(in)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v", name, err)
		}
		var refusal *domain.PreflightRefusal
		if err != nil && !errors.As(err, &refusal) {
			t.Errorf("%s: not a preflight refusal: %v", name, err)
		}
	}
}

// AdSetEntryError keeps what callers match on.
func TestAdSetEntryError(t *testing.T) {
	if err := errors.New("x"); AdSetEntryError(0, err) != err || AdSetEntryError(2, nil) != nil {
		t.Error("entry 0 or a nil error was changed")
	}
	if msg, ok := BidAmountReason(AdSetEntryError(2, &bidAmountError{msg: "too low"})); !ok || msg != "metaConfig.adSets entry 2: too low" {
		t.Errorf("bid: %q %v", msg, ok)
	}
	if msg, ok := BudgetAmountReason(AdSetEntryError(2, invalidBudgetAmount("too low"))); !ok || msg != "metaConfig.adSets entry 2: too low" {
		t.Errorf("budget: %q %v", msg, ok)
	}
	err := AdSetEntryError(2, creativeOptionInvalid("costCap", "bad"))
	if !errors.Is(err, domain.ErrCreateConfigInvalid) || err.Error() != domain.ErrCreateConfigInvalid.Error()+": metaConfig.adSets entry 2: costCap: bad" {
		t.Errorf("config: %v", err)
	}
	up := &transportError{Method: "GET", Path: "/x", Err: errors.New("reset")}
	var got *transportError
	var refusal *domain.PreflightRefusal
	if err := AdSetEntryError(2, up); !errors.As(err, &got) || errors.As(err, &refusal) {
		t.Errorf("an upstream error changed kind: %v", err)
	}
}

func TestUpdateAdSetsStatus(t *testing.T) {
	ids := []string{"201", "202"}
	twoAds := map[string]string{"201": `{"data":[{"id":"401"},{"id":"403"}]}`, "202": `{"data":[{"id":"402"}]}`}
	run := func(ads, fail map[string]string, status string, heldSets, heldAds []string) (string, error) {
		s := newAdSetsServer(t, fail)
		s.ads = ads
		err := biddingClient(s.URL, 100).UpdateAdSetsStatus(context.Background(), "101", ids, status, heldSets, heldAds)
		return strings.Join(s.sent(""), ","), err
	}
	const reads = "GET /201/ads,GET /202/ads"
	if got, err := run(twoAds, nil, StatusActive, nil, nil); err != nil || got != reads+",POST 401,POST 403,POST 201,POST 402,POST 202,POST 101" {
		t.Errorf("activate: %s %v", got, err)
	}
	if got, err := run(twoAds, nil, StatusActive, []string{"202"}, []string{"403"}); err != nil || got != reads+",POST 401,POST 201,POST 402,POST 101" {
		t.Errorf("activate holding: %s %v", got, err)
	}
	// An ad set without ads, or one whose ads cannot be read, stops the resume before any write.
	if got, err := run(map[string]string{"201": twoAds["201"], "202": `{"data":[]}`}, nil, StatusActive, nil, nil); !IsNotServable(err) || strings.Contains(got, "POST") {
		t.Errorf("no ads: %s %v", got, err)
	}
	if got, err := run(map[string]string{"201": twoAds["201"]}, nil, StatusActive, nil, nil); err == nil || IsOutcomeUnconfirmed(err) || strings.Contains(got, "POST") {
		t.Errorf("unreadable ads: %s %v", got, err)
	}
	// A held ad set needs no ads, but something must have one.
	if got, err := run(map[string]string{"201": twoAds["201"], "202": `{"data":[]}`}, nil, StatusActive, []string{"202"}, nil); err != nil || got != reads+",POST 401,POST 403,POST 201,POST 101" {
		t.Errorf("held without ads: %s %v", got, err)
	}
	if got, err := run(map[string]string{"201": `{"data":[]}`, "202": `{"data":[]}`}, nil, StatusActive, ids, nil); !IsNotServable(err) || strings.Contains(got, "POST") {
		t.Errorf("no ads at all: %s %v", got, err)
	}
	if err := biddingClient("http://127.0.0.1:0", 100).UpdateAdSetsStatus(context.Background(), "101", nil, StatusActive, nil, nil); !IsNotServable(err) {
		t.Errorf("no ad set left: %v", err)
	}
	// A refusal of the first write changed nothing; a later one is unconfirmed. The campaign stays paused.
	refused := `400 {"error":{"message":"bad","code":100}}`
	if got, err := run(twoAds, map[string]string{"401 1": refused}, StatusActive, nil, nil); err == nil || IsOutcomeUnconfirmed(err) || strings.Contains(got, "POST 101") {
		t.Errorf("first write refused: %s %v", got, err)
	}
	if got, err := run(twoAds, map[string]string{"202 1": refused}, StatusActive, nil, nil); !IsOutcomeUnconfirmed(err) || strings.Contains(got, "POST 101") {
		t.Errorf("later write refused: %s %v", got, err)
	}
	// Pausing sends the campaign first and goes on past a failed ad set.
	if got, err := run(twoAds, map[string]string{"401 1": refused}, StatusPaused, nil, nil); !IsOutcomeUnconfirmed(err) || !strings.HasPrefix(got, "POST 101,") || !strings.Contains(got, "POST 402,POST 202") {
		t.Errorf("pause: %s %v", got, err)
	}
	if err := biddingClient("http://127.0.0.1:0", 100).UpdateAdSetsStatus(context.Background(), "101", []string{"201", "x"}, StatusActive, nil, nil); err == nil {
		t.Error("a malformed ad set id was accepted")
	}
}

// Without adSets the stored result has none of the new keys.
func TestCreateCampaign_OneAdSetResultIsUnchanged(t *testing.T) {
	s := newAdSetsServer(t, nil)
	r, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), metaFieldInput())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(r)
	if strings.Contains(string(raw), `"AdSets"`) || strings.Count(string(raw), `"AdSetID"`) != 1 || r.AdSetID != "201" {
		t.Errorf("result = %s", raw)
	}
}
