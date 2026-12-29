// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

const (
	boostTestPost = "987654321_555"
	boostTestTags = "utm_campaign=hs1&utm_content=variant-1&utm_medium=paid-social&utm_source=meta&utm_term=kubecon"

	boostGoodPost = `{"id":"987654321_555","from":{"id":"987654321"},"is_published":true,"is_inline_created":false,"is_expired":false,"is_eligible_for_promotion":true,"promotable_id":"987654321_555"}`
)

// reply is one stubbed answer; a zero status is 200.
type reply struct {
	status int
	body   string
}

// boostServer stubs a boost create and records every request, and every POST body as sent.
type boostServer struct {
	t       *testing.T
	mu      sync.Mutex
	replies map[string]reply
	reqs    []string
	bodies  []string
	fields  map[string]string // the fields each GET asked for, by key
}

// boostReplies are a successful create's answers, by "METHOD last-path-segment".
func boostReplies() map[string]reply {
	return map[string]reply{
		"GET act_777":         {body: `{"name":"LF Core","account_status":1,"currency":"USD"}`},
		"GET 987654321_555":   {body: boostGoodPost},
		"POST campaigns":      {body: `{"id":"120100000000123"}`},
		"POST adsets":         {body: `{"id":"120200000000456"}`},
		"POST adcreatives":    {body: `{"id":"120300000000789"}`},
		"GET 120300000000789": {body: `{"id":"120300000000789","object_story_id":"987654321_555","url_tags":"` + boostTestTags + `"}`},
		"POST ads":            {body: `{"id":"120400000000321"}`},
	}
}

func startBoostServer(t *testing.T, replies map[string]reply) (*boostServer, *Client) {
	t.Helper()
	s := &boostServer{t: t, replies: replies, fields: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	return s, biddingClient(srv.URL, 100)
}

func (s *boostServer) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.t.Errorf("read body: %v", err)
	}
	key := r.Method + " " + r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reqs = append(s.reqs, key)
	if r.Method == http.MethodGet {
		s.fields[key] = r.URL.Query().Get("fields")
	}
	if r.Method == http.MethodPost {
		s.bodies = append(s.bodies, string(body))
	}
	if key == "GET 987654321_555" && r.URL.Query().Get("fields") != boostPostFields {
		s.t.Errorf("post read asks for %q", r.URL.Query().Get("fields"))
	}
	w.Header().Set("Content-Type", "application/json")
	rep, ok := s.replies[key]
	if !ok {
		s.t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		rep = reply{status: http.StatusNotFound, body: `{}`}
	}
	if rep.status != 0 {
		w.WriteHeader(rep.status)
	}
	_, _ = io.WriteString(w, rep.body)
}

// sent returns the requests and the POST bodies so far.
func (s *boostServer) sent() (reqs, bodies []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reqs), slices.Clone(s.bodies)
}

func (s *boostServer) count(key string) int {
	reqs, _ := s.sent()
	n := 0
	for _, r := range reqs {
		if r == key {
			n++
		}
	}
	return n
}

// asked fails the test unless the GET key asked for exactly want. The stub answers whatever is asked, so
// a field no longer requested would otherwise go unnoticed.
func (s *boostServer) asked(t *testing.T, key, want string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if got := s.fields[key]; got != want {
		t.Errorf("%s asked for %q, want %q", key, got, want)
	}
}

func (s *boostServer) posts() int {
	_, bodies := s.sent()
	return len(bodies)
}

func boostInput() CampaignInput {
	in := metaFieldInput()
	in.HSToken = "hs1"
	in.Variants = nil
	in.Format = "Boost"
	in.BoostPost = boostTestPost
	return in
}

// TestCreateCampaign_BoostPromotesTheExistingPost pins every POST body of a boost, all PAUSED, and that
// the post is read once before the first of them.
func TestCreateCampaign_BoostPromotesTheExistingPost(t *testing.T) {
	s, c := startBoostServer(t, boostReplies())
	in := boostInput()
	in.InstagramUserID = "17840000000000001"
	res, err := c.CreateCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	reqs, bodies := s.sent()
	wantReqs := []string{"GET act_777", "GET 987654321_555", "POST campaigns", "POST adsets", "POST adcreatives", "GET 120300000000789", "POST ads"}
	if !slices.Equal(reqs, wantReqs) {
		t.Errorf("requests = %v, want %v", reqs, wantReqs)
	}
	want := []string{
		`{"is_adset_budget_sharing_enabled":false,"name":"Events | KubeCon | NA | Traffic | Intent | Boost | tlf | MoFU","objective":"OUTCOME_TRAFFIC","special_ad_categories":[],"status":"PAUSED"}`,
		`{"bid_strategy":"LOWEST_COST_WITHOUT_CAP","billing_event":"IMPRESSIONS","campaign_id":"120100000000123","daily_budget":50000,"end_time":"2026-08-31T23:59:59+0000","name":"KubeCon - Traffic","optimization_goal":"LINK_CLICKS","start_time":"2026-08-01T00:00:00+0000","status":"PAUSED","targeting":{"facebook_positions":["feed"],"geo_locations":{"countries":["US"]},"instagram_positions":["stream"],"publisher_platforms":["facebook","instagram"]}}`,
		`{"instagram_user_id":"17840000000000001","name":"KubeCon - Boost 555","object_story_id":"987654321_555","url_tags":"` + strings.ReplaceAll(boostTestTags, "&", `\u0026`) + `"}`,
		`{"adset_id":"120200000000456","creative":{"creative_id":"120300000000789"},"name":"KubeCon - Ad 1","status":"PAUSED"}`,
	}
	if !slices.Equal(bodies, want) {
		t.Errorf("bodies =\n%s\nwant\n%s", strings.Join(bodies, "\n"), strings.Join(want, "\n"))
	}
	if res.Format != FormatBoost || res.BoostedPostID != boostTestPost || res.AdCount != 1 || len(res.Ads) != 1 ||
		res.Ads[0].AdID != "120400000000321" || res.Ads[0].CreativeID != "120300000000789" {
		t.Errorf("result = %+v", res)
	}
	if steps := strings.Join(res.Steps, "\n"); strings.Contains(steps, "Warning: ") {
		t.Errorf("steps = %s", steps)
	}
}

// TestCreateCampaign_BoostOptsOutOfAdvantageCreative: with the deployment's Advantage+ setting on, every
// feature and the multi-advertiser placement are opted out.
func TestCreateCampaign_BoostOptsOutOfAdvantageCreative(t *testing.T) {
	s, c := startBoostServer(t, boostReplies())
	in := boostInput()
	in.CreativeEnrollment = EnrollOptOut
	if _, err := c.CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, bodies := s.sent()
	creative := bodies[2]
	for _, f := range slices.Concat(advantageCreativeCommonFeatures, advantageCreativeImageFeatures, advantageCreativeVideoFeatures) {
		if !strings.Contains(creative, `"`+f+`":{"enroll_status":"OPT_OUT"}`) {
			t.Errorf("creative does not opt out of %s: %s", f, creative)
		}
	}
	if !strings.Contains(creative, `"contextual_multi_ads":{"enroll_status":"OPT_OUT"}`) || strings.Contains(creative, "OPT_IN") {
		t.Errorf("creative = %s", creative)
	}
}

// TestCreateCampaign_BoostObjectives: awareness, engagement, traffic and the default are created.
func TestCreateCampaign_BoostObjectives(t *testing.T) {
	for _, objective := range []string{"", "traffic", "Engagement", "awareness"} {
		s, c := startBoostServer(t, boostReplies())
		in := boostInput()
		in.Objective = objective
		if res, err := c.CreateCampaign(context.Background(), in); err != nil || res.AdCount != 1 || s.posts() != 4 {
			t.Errorf("objective %q: err %v, %d POSTs", objective, err, s.posts())
		}
	}
}

// TestCreateCampaign_BoostRefusedBeforeAnyRequest: each input a boost cannot carry, and a boostPost that
// is malformed, another Page's or without the format, is refused with no request at all.
func TestCreateCampaign_BoostRefusedBeforeAnyRequest(t *testing.T) {
	cases := []struct {
		name, want string
		mut        func(*CampaignInput)
	}{
		{"no post", "needs the id of an existing Page post", func(in *CampaignInput) { in.BoostPost = "" }},
		{"bare post id", "needs the id of an existing Page post", func(in *CampaignInput) { in.BoostPost = "555" }},
		{"path in the id", "needs the id of an existing Page post", func(in *CampaignInput) { in.BoostPost = "987654321_555/comments" }},
		{"newline after the id", "needs the id of an existing Page post", func(in *CampaignInput) { in.BoostPost = "987654321_555\n" }},
		{"another Page", "post of another Page", func(in *CampaignInput) { in.BoostPost = "123_555" }},
		{"post without the format", "applies only to format boost", func(in *CampaignInput) { in.Format, in.Variants = "", metaFieldInput().Variants }},
		{"post with carousel", "applies only to format boost", func(in *CampaignInput) { in.Format, in.Variants = "carousel", carouselInput().Variants }},
		{"variants", "variants", func(in *CampaignInput) { in.Variants = metaFieldInput().Variants }},
		{"lead form", "leadFormId", func(in *CampaignInput) { in.Objective, in.LeadFormID = "leads", "123" }},
		{"button", "callToAction", func(in *CampaignInput) { in.CallToAction = "SIGN_UP" }},
		{"conversion event", "conversionEvent", func(in *CampaignInput) { in.ConversionEvent = "PURCHASE" }},
		{"pixel", "pixelId", func(in *CampaignInput) { in.PixelID = "123" }},
		{"manual bidding", "manual bidding", func(in *CampaignInput) { in.BidCap = 2 }},
		{"advantage creative", "advantageCreative", func(in *CampaignInput) { in.CreativeEnrollment = EnrollOptIn }},
		{"leads", "cannot be used with format boost", func(in *CampaignInput) { in.Objective = "leads" }},
		{"conversions", "cannot be used with format boost", func(in *CampaignInput) { in.Objective = "conversions" }},
		{"long name", "boost ad-creative name is", func(in *CampaignInput) { in.EventName = strings.Repeat("é", 246) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, c := startBoostServer(t, nil)
			in := boostInput()
			tc.mut(&in)
			res, err := c.CreateCampaign(context.Background(), in)
			if res != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCampaign = %v, %v; want a refusal containing %q", res, err, tc.want)
			}
			if _, ok := domain.AsPreflightRefusal(err); !ok && !errors.Is(err, domain.ErrCreateConfigInvalid) {
				t.Errorf("error %v is neither a refusal nor an invalid config", err)
			}
			if reqs, _ := s.sent(); len(reqs) != 0 {
				t.Errorf("requests = %v, want none", reqs)
			}
		})
	}
}

// TestCreateCampaign_BoostPostReadRefusals: a post that is not the Page's, not public, not promotable or
// not readable stops the create after one read, with no POST and nothing Meta wrote in the error.
func TestCreateCampaign_BoostPostReadRefusals(t *testing.T) {
	const secret = "SECRET-UPSTREAM-TEXT"
	swap := func(old, repl string) reply {
		if !strings.Contains(boostGoodPost, old) {
			t.Fatalf("%s is not in the good post", old)
		}
		return reply{body: strings.Replace(boostGoodPost, old, repl, 1)}
	}
	graphErr := func(status int, code string) reply {
		return reply{status: status, body: `{"error":{"message":"` + secret + `","error_user_msg":"` + secret + `",` + code + `}}`}
	}
	cases := []struct {
		name, want string
		refusal    bool
		answer     reply
	}{
		{"another id", "did not describe that post", false, swap(`"id":"987654321_555"`, `"id":"987654321_556"`)},
		{"visitor post", "was not published by this connection's Page", true, swap(`"from":{"id":"987654321"}`, `"from":{"id":"42424242"}`)},
		{"no author", "did not say who published it", false, swap(`"from":{"id":"987654321"},`, ``)},
		{"unpublished", "is not published on the Page", true, swap(`"is_published":true`, `"is_published":false`)},
		{"published unknown", "did not say whether it is published", false, swap(`"is_published":true,`, ``)},
		{"ad's own post", "is not published on the Page", true, swap(`"is_inline_created":false`, `"is_inline_created":true`)},
		{"inline unknown", "did not say whether it is published", false, swap(`"is_inline_created":false,`, ``)},
		{"expired", "has expired", true, swap(`"is_expired":false`, `"is_expired":true`)},
		{"expiry unknown", "did not say whether it has expired", false, swap(`"is_expired":false,`, ``)},
		{"expiry null", "did not say whether it has expired", false, swap(`"is_expired":false`, `"is_expired":null`)},
		{"another promotable id", `Meta names "987654321_777"`, true, swap(`"promotable_id":"987654321_555"`, `"promotable_id":"987654321_777"`)},
		{"odd promotable id", "cannot be promoted under this id", true, swap(`"promotable_id":"987654321_555"`, `"promotable_id":"`+secret+`"`)},
		{"not eligible", "not eligible for promotion", true, swap(`"is_eligible_for_promotion":true`, `"is_eligible_for_promotion":false`)},
		{"eligibility unknown", "did not say whether it can be promoted", false, swap(`"is_eligible_for_promotion":true,`, ``)},
		{"not json", "987654321_555", false, reply{body: secret}},
		{"page permission", "not allowed to read post", true, graphErr(400, `"code":283`)},
		{"app permission", "not allowed to read post", true, graphErr(400, `"code":10`)},
		{"forbidden", "not allowed to read post", true, graphErr(403, `"code":200`)},
		{"forbidden without a code", "not allowed to read post", true, graphErr(403, `"type":"OAuthException"`)},
		{"forbidden for another reason", "could not be read (HTTP 403, Meta code 368)", false, graphErr(403, `"code":368`)},
		{"missing or hidden", "does not exist, or this connection cannot see it", true, graphErr(400, `"code":100,"error_subcode":33`)},
		{"expired token", "could not be read (HTTP 400, Meta code 190)", false, graphErr(400, `"code":190`)},
		{"bad field", "could not be read (HTTP 400, Meta code 100)", false, graphErr(400, `"code":100`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			replies := boostReplies()
			replies["GET 987654321_555"] = tc.answer
			s, c := startBoostServer(t, replies)
			res, err := c.CreateCampaign(context.Background(), boostInput())
			if res != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCampaign = %v, %v; want an error containing %q", res, err, tc.want)
			}
			if _, ok := domain.AsPreflightRefusal(err); ok != tc.refusal {
				t.Errorf("preflight refusal = %v, want %v (%v)", ok, tc.refusal, err)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "42424242") {
				t.Errorf("error quotes Meta: %v", err)
			}
			if s.posts() != 0 || s.count("GET 987654321_555") != 1 {
				t.Errorf("%d POSTs and %d post reads, want 0 and 1", s.posts(), s.count("GET 987654321_555"))
			}
		})
	}
}

// TestCreateCampaign_BoostPromotableIDMayOmitThePage: a promotable_id that is absent or only the post
// part names the same post.
func TestCreateCampaign_BoostPromotableIDMayOmitThePage(t *testing.T) {
	for _, repl := range []string{`"promotable_id":"555"`, `"promotable_id":""`} {
		replies := boostReplies()
		replies["GET 987654321_555"] = reply{body: strings.Replace(boostGoodPost, `"promotable_id":"987654321_555"`, repl, 1)}
		_, c := startBoostServer(t, replies)
		if res, err := c.CreateCampaign(context.Background(), boostInput()); err != nil || res.AdCount != 1 {
			t.Errorf("%s: %v", repl, err)
		}
	}
}

// TestCreateCampaign_BoostCreativeAndAdOutcomes: the campaign and ad set stay recorded whatever happens
// to the creative or the ad, and a creative of another post never gets an ad.
func TestCreateCampaign_BoostCreativeAndAdOutcomes(t *testing.T) {
	const creative = "GET 120300000000789"
	cases := []struct {
		name, key, want string
		answer          reply
		ads, adPosts    int
	}{
		{"creative refused", "POST adcreatives", "Boost ad failed: ", reply{400, `{"error":{"message":"no","code":100}}`}, 0, 0},
		{"creative unconfirmed", "POST adcreatives", "UNCONFIRMED", reply{500, `{}`}, 0, 0},
		{"creative without a usable id", "POST adcreatives", "UNCONFIRMED", reply{body: `{"id":"x/y"}`}, 0, 0},
		{"creative of another post", creative, "promotes another post", reply{body: `{"id":"120300000000789","object_story_id":"987654321_9"}`}, 0, 0},
		{"creative unreadable", creative, "could not be read back", reply{400, `{"error":{"message":"no","code":100}}`}, 0, 0},
		{"creative naming two posts", creative, "could not be read back", reply{body: `{"id":"120300000000789","object_story_id":"987654321_9","Object_Story_Id":"987654321_555"}`}, 0, 0},
		{"creative without a post", creative, "orphaned creative: 120300000000789", reply{body: `{"id":"120300000000789"}`}, 0, 0},
		{"creative with other tags", creative, "attributed wrongly", reply{body: `{"id":"120300000000789","object_story_id":"987654321_555","url_tags":"utm_campaign=other"}`}, 1, 1},
		{"ad refused", "POST ads", "orphaned creative: 120300000000789", reply{400, `{"error":{"message":"no","code":100}}`}, 0, 1},
		{"ad unconfirmed", "POST ads", "UNCONFIRMED", reply{500, `{}`}, 0, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			replies := boostReplies()
			replies[tc.key] = tc.answer
			s, c := startBoostServer(t, replies)
			res, err := c.CreateCampaign(context.Background(), boostInput())
			if err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			if res.CampaignID == "" || res.AdSetID == "" || res.AdCount != tc.ads || len(res.Ads) != tc.ads || res.Format != FormatBoost {
				t.Errorf("result = %+v", res)
			}
			if steps := strings.Join(res.Steps, "\n"); !strings.Contains(steps, tc.want) {
				t.Errorf("steps = %s\nwant %q", steps, tc.want)
			}
			if got := s.count("POST ads"); got != tc.adPosts {
				t.Errorf("%d ad POSTs, want %d", got, tc.adPosts)
			}
		})
	}
}

// boostReuseReplies answers a by-name create whose campaign and ad set already exist.
func boostReuseReplies(t *testing.T, ads reply) map[string]reply {
	t.Helper()
	s, c := startBoostServer(t, boostReplies())
	if _, err := c.CreateCampaign(context.Background(), boostInput()); err != nil {
		t.Fatalf("first create: %v", err)
	}
	_, bodies := s.sent()
	replies := boostReplies()
	replies["GET campaigns"] = reply{body: `{"data":[` + strings.Replace(bodies[0], "{", `{"id":"120100000000123",`, 1) + `]}`}
	replies["GET adsets"] = reply{body: `{"data":[` + strings.Replace(bodies[1], "{", `{"id":"120200000000456",`, 1) + `]}`}
	replies["GET ads"] = ads
	return replies
}

// TestCreateCampaign_BoostRetryByName: when the campaign and ad set are found by name, the ad already
// promoting the post is returned, an empty ad set gets it, and anything else is refused or retained.
func TestCreateCampaign_BoostRetryByName(t *testing.T) {
	row := func(post, status string) string {
		return `{"id":"120400000000321","status":"` + status + `","creative":{"id":"120300000000789","object_story_id":"` + post + `"}}`
	}
	cases := []struct {
		name  string
		ads   reply
		posts int
		is    error
		kept  bool
	}{
		{"same post", reply{body: `{"data":[` + row(boostTestPost, "PAUSED") + `]}`}, 0, nil, true},
		{"no ad yet", reply{body: `{"data":[]}`}, 2, nil, true},
		{"another post", reply{body: `{"data":[` + row("987654321_9", "PAUSED") + `]}`}, 0, errLookupConflict, false},
		{"a dark post", reply{body: `{"data":[` + row("", "PAUSED") + `]}`}, 0, errLookupConflict, false},
		{"archived ad", reply{body: `{"data":[` + row(boostTestPost, "ARCHIVED") + `]}`}, 0, errLookupConflict, false},
		{"two ads", reply{body: `{"data":[` + row(boostTestPost, "PAUSED") + `,` + row(boostTestPost, "PAUSED") + `]}`}, 0, errLookupConflict, false},
		{"more pages", reply{body: `{"data":[],"paging":{"next":"https://graph.example/next"}}`}, 0, errLookupAmbiguous, true},
		{"unreadable", reply{400, `{"error":{"message":"no","code":100}}`}, 0, errLookupAmbiguous, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, c := startBoostServer(t, boostReuseReplies(t, tc.ads))
			in := boostInput()
			in.ReconcileByName = true
			res, err := c.CreateCampaign(context.Background(), in)
			if (tc.is == nil && err != nil) || !errors.Is(err, tc.is) || (res != nil) != tc.kept {
				t.Fatalf("CreateCampaign = %+v, %v; want error %v, result kept %v", res, err, tc.is, tc.kept)
			}
			if s.posts() != tc.posts {
				t.Errorf("%d POSTs, want %d", s.posts(), tc.posts)
			}
			if tc.is == nil && (res.AdCount != 1 || res.Ads[0].AdID != "120400000000321") {
				t.Errorf("result = %+v", res)
			}
		})
	}
}

// TestBuildCampaignName_BoostDiffersFromTheDarkPostCampaign: only the Ad Format segment differs.
func TestBuildCampaignName_BoostDiffersFromTheDarkPostCampaign(t *testing.T) {
	boost, dark := boostInput(), metaFieldInput()
	got, plain := buildCampaignName(boost, []string{"US"}), buildCampaignName(dark, []string{"US"})
	if got == plain || strings.Replace(got, " | Boost | ", " | Social | ", 1) != plain {
		t.Errorf("boost name %q, dark-post name %q", got, plain)
	}
}

// TestCreateCampaign_BodiesWithoutBoostAreUnchanged pins, byte for byte, every POST body of a create
// without boostPost, and that it makes no post read.
func TestCreateCampaign_BodiesWithoutBoostAreUnchanged(t *testing.T) {
	single := metaFieldInput()
	single.HSToken = "hs1"
	advantage := metaFieldInput()
	advantage.Format, advantage.CreativeEnrollment, advantage.Objective = "single", EnrollOptOut, "engagement"
	carousel := metaFieldInput()
	carousel.Format = "carousel"
	carousel.Variants = []AdVariant{
		{PrimaryText: "Join us", Headline: "One", ImageURL: "https://cdn.example.org/1.png"},
		{PrimaryText: "Join us", Headline: "Two", ImageURL: "https://cdn.example.org/2.png"},
	}
	for _, tc := range []struct {
		name string
		in   CampaignInput
		want []string
	}{
		{"single", single, []string{
			`{"is_adset_budget_sharing_enabled":false,"name":"Events | KubeCon | NA | Traffic | Intent | Social | tlf | MoFU","objective":"OUTCOME_TRAFFIC","special_ad_categories":[],"status":"PAUSED"}`,
			`{"bid_strategy":"LOWEST_COST_WITHOUT_CAP","billing_event":"IMPRESSIONS","campaign_id":"120100000000123","daily_budget":50000,"end_time":"2026-08-31T23:59:59+0000","name":"KubeCon - Traffic","optimization_goal":"LINK_CLICKS","start_time":"2026-08-01T00:00:00+0000","status":"PAUSED","targeting":{"facebook_positions":["feed"],"geo_locations":{"countries":["US"]},"instagram_positions":["stream"],"publisher_platforms":["facebook","instagram"]}}`,
			`{"name":"KubeCon - Variant 1","object_story_spec":{"link_data":{"call_to_action":{"type":"LEARN_MORE","value":{"link":"https://events.example.org/kubecon?utm_campaign=hs1\u0026utm_content=variant-1\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon"}},"link":"https://events.example.org/kubecon?utm_campaign=hs1\u0026utm_content=variant-1\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon","message":"Join us","name":"KubeCon 2026"},"page_id":"987654321"}}`,
			`{"adset_id":"120200000000456","creative":{"creative_id":"120300000000789"},"name":"KubeCon - Ad 1","status":"PAUSED"}`,
		}},
		{"advantage opt-out", advantage, []string{
			`{"is_adset_budget_sharing_enabled":false,"name":"Events | KubeCon | NA | Engagement | Intent | Social | tlf | MoFU","objective":"OUTCOME_ENGAGEMENT","special_ad_categories":[],"status":"PAUSED"}`,
			`{"bid_strategy":"LOWEST_COST_WITHOUT_CAP","billing_event":"IMPRESSIONS","campaign_id":"120100000000123","daily_budget":50000,"end_time":"2026-08-31T23:59:59+0000","name":"KubeCon - Engagement","optimization_goal":"POST_ENGAGEMENT","promoted_object":{"page_id":"987654321"},"start_time":"2026-08-01T00:00:00+0000","status":"PAUSED","targeting":{"facebook_positions":["feed"],"geo_locations":{"countries":["US"]},"instagram_positions":["stream"],"publisher_platforms":["facebook","instagram"]}}`,
			`{"contextual_multi_ads":{"enroll_status":"OPT_OUT"},"degrees_of_freedom_spec":{"creative_features_spec":{"adapt_to_placement":{"enroll_status":"OPT_OUT"},"enhance_cta":{"enroll_status":"OPT_OUT"},"image_animation":{"enroll_status":"OPT_OUT"},"image_touchups":{"enroll_status":"OPT_OUT"},"text_optimizations":{"enroll_status":"OPT_OUT"}}},"name":"KubeCon - Variant 1","object_story_spec":{"link_data":{"call_to_action":{"type":"LEARN_MORE","value":{"link":"https://events.example.org/kubecon?utm_campaign=kubecon\u0026utm_content=variant-1\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon"}},"link":"https://events.example.org/kubecon?utm_campaign=kubecon\u0026utm_content=variant-1\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon","message":"Join us","name":"KubeCon 2026"},"page_id":"987654321"}}`,
			`{"adset_id":"120200000000456","creative":{"creative_id":"120300000000789"},"name":"KubeCon - Ad 1","status":"PAUSED"}`,
		}},
		{"carousel", carousel, []string{
			`{"is_adset_budget_sharing_enabled":false,"name":"Events | KubeCon | NA | Traffic | Intent | Social | tlf | MoFU","objective":"OUTCOME_TRAFFIC","special_ad_categories":[],"status":"PAUSED"}`,
			`{"bid_strategy":"LOWEST_COST_WITHOUT_CAP","billing_event":"IMPRESSIONS","campaign_id":"120100000000123","daily_budget":50000,"end_time":"2026-08-31T23:59:59+0000","name":"KubeCon - Traffic","optimization_goal":"LINK_CLICKS","start_time":"2026-08-01T00:00:00+0000","status":"PAUSED","targeting":{"facebook_positions":["feed"],"geo_locations":{"countries":["US"]},"instagram_positions":["stream"],"publisher_platforms":["facebook","instagram"]}}`,
			`{"name":"KubeCon - Carousel","object_story_spec":{"link_data":{"child_attachments":[{"call_to_action":{"type":"LEARN_MORE","value":{"link":"https://events.example.org/kubecon?utm_campaign=kubecon\u0026utm_content=variant-1\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon"}},"link":"https://events.example.org/kubecon?utm_campaign=kubecon\u0026utm_content=variant-1\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon","name":"One","picture":"https://cdn.example.org/1.png"},{"call_to_action":{"type":"LEARN_MORE","value":{"link":"https://events.example.org/kubecon?utm_campaign=kubecon\u0026utm_content=variant-2\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon"}},"link":"https://events.example.org/kubecon?utm_campaign=kubecon\u0026utm_content=variant-2\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon","name":"Two","picture":"https://cdn.example.org/2.png"}],"link":"https://events.example.org/kubecon?utm_campaign=kubecon\u0026utm_content=variant-1\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon","message":"Join us"},"page_id":"987654321"}}`,
			`{"adset_id":"120200000000456","creative":{"creative_id":"120300000000789"},"name":"KubeCon - Carousel Ad","status":"PAUSED"}`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replies := boostReplies()
			delete(replies, "GET 987654321_555")
			s, c := startBoostServer(t, replies)
			if _, err := c.CreateCampaign(context.Background(), tc.in); err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			reqs, bodies := s.sent()
			if !slices.Equal(bodies, tc.want) || len(reqs) != 5 {
				t.Errorf("requests %v; bodies =\n%s\nwant\n%s", reqs, strings.Join(bodies, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}
