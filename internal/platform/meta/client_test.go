// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// fixedMetaClock pins the clock so date-based tests (StartDate/EndDate) stay
// valid regardless of the wall clock. Chosen before the test fixtures' dates.
func fixedMetaClock() func() time.Time {
	return func() time.Time { return time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC) }
}

// urlWithUserinfo composes a URL with embedded userinfo at runtime, so the test
// source never contains a literal "user:pass@host" — which secretlint's
// basic-auth rule (MegaLinter) flags as a credential and fails CI on. The
// composed value still exercises the userinfo-rejection paths.
func urlWithUserinfo(scheme, user, pass, hostAndRest string) string {
	cred := user
	if pass != "" {
		cred += ":" + pass
	}
	return scheme + "://" + cred + "@" + hostAndRest
}

// roundTripFunc adapts a function to http.RoundTripper for tests that need to
// inject transport-level errors (e.g. a canceled context) deterministically.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// ---------------------------------------------------------------------------
// Objective -> parameter mapping
// ---------------------------------------------------------------------------

func TestObjectiveParamsMapping(t *testing.T) {
	cases := []struct {
		objective string
		campaign  string
		optGoal   string
		promoted  PromotedObjectType
	}{
		{"awareness", "OUTCOME_AWARENESS", "REACH", PromotedObjectNone},
		{"traffic", "OUTCOME_TRAFFIC", "LINK_CLICKS", PromotedObjectNone},
		{"engagement", "OUTCOME_ENGAGEMENT", "POST_ENGAGEMENT", PromotedObjectPageID},
		{"leads", "OUTCOME_TRAFFIC", "LINK_CLICKS", PromotedObjectNone},
		{"conversions", "OUTCOME_SALES", "OFFSITE_CONVERSIONS", PromotedObjectPixelID},
	}
	for _, tc := range cases {
		p, ok := ObjectiveParamsFor(tc.objective)
		if !ok {
			t.Fatalf("objective %q not found", tc.objective)
		}
		if p.CampaignObjective != tc.campaign {
			t.Errorf("%s: campaign objective = %q, want %q", tc.objective, p.CampaignObjective, tc.campaign)
		}
		if p.OptimizationGoal != tc.optGoal {
			t.Errorf("%s: optimization goal = %q, want %q", tc.objective, p.OptimizationGoal, tc.optGoal)
		}
		if p.PromotedObjectType != tc.promoted {
			t.Errorf("%s: promoted type = %q, want %q", tc.objective, p.PromotedObjectType, tc.promoted)
		}
	}

	if _, ok := ObjectiveParamsFor("nonsense"); ok {
		t.Errorf("unknown objective unexpectedly found")
	}
}

func TestBuildPromotedObject(t *testing.T) {
	// page_id objective
	po, err := buildPromotedObject("engagement", "PAGE1", "", "")
	if err != nil {
		t.Fatalf("engagement: %v", err)
	}
	if po["page_id"] != "PAGE1" {
		t.Errorf("engagement promoted_object = %v", po)
	}

	// pixel_id objective without pixel -> error
	if _, err := buildPromotedObject("conversions", "PAGE1", "  ", ""); err == nil {
		t.Errorf("expected error for conversions without pixelID")
	}

	// pixel_id objective with a valid (numeric) pixel — surrounding whitespace is
	// trimmed. Meta Pixel IDs are numeric strings.
	po, err = buildPromotedObject("conversions", "PAGE1", " 1234567890 ", "")
	if err != nil {
		t.Fatalf("conversions: %v", err)
	}
	if po["pixel_id"] != "1234567890" || po["custom_event_type"] != "PURCHASE" {
		t.Errorf("conversions promoted_object = %v", po)
	}

	// pixel_id objective with a malformed (non-numeric) pixel -> error, so a bad
	// pixel id fails before any campaign is created rather than at ad-set time.
	if _, err := buildPromotedObject("conversions", "PAGE1", "PIX9", ""); err == nil {
		t.Errorf("expected error for conversions with a non-numeric pixelID")
	}

	// none objective
	po, err = buildPromotedObject("traffic", "PAGE1", "", "")
	if err != nil {
		t.Fatalf("traffic: %v", err)
	}
	if po != nil {
		t.Errorf("traffic promoted_object = %v, want nil", po)
	}
}

// ---------------------------------------------------------------------------
// Placement targeting
// ---------------------------------------------------------------------------

func TestBuildPlacementTargetingDefaults(t *testing.T) {
	// Defaults enable facebook feed + instagram feed only.
	tg, err := buildPlacementTargeting(Placement{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	pp, _ := tg["publisher_platforms"].([]string)
	if !contains(pp, "facebook") || !contains(pp, "instagram") {
		t.Errorf("publisher_platforms = %v, want facebook+instagram", pp)
	}
	if contains(pp, "audience_network") {
		t.Errorf("audience_network should be off by default")
	}
	fbPos, _ := tg["facebook_positions"].([]string)
	if !contains(fbPos, "feed") {
		t.Errorf("facebook_positions = %v, want feed", fbPos)
	}
}

func TestBuildPlacementTargetingNoneEnabled(t *testing.T) {
	f := false
	_, err := buildPlacementTargeting(Placement{
		FacebookFeed:  &f,
		InstagramFeed: &f,
	})
	if err == nil {
		t.Fatalf("expected error when no placement is enabled")
	}
	if !strings.Contains(err.Error(), "at least one placement") {
		t.Errorf("error = %v", err)
	}
}

// ---------------------------------------------------------------------------
// Geo / region / validation helpers
// ---------------------------------------------------------------------------

func TestValidateGeoTargets(t *testing.T) {
	got := validateGeoTargets([]string{" us ", "gb", "zzz", "1", "de"})
	want := []string{"US", "GB", "DE"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("validateGeoTargets = %v, want %v", got, want)
	}
	if def := validateGeoTargets([]string{"!!!"}); strings.Join(def, ",") != "US" {
		t.Errorf("default = %v, want [US]", def)
	}
}

// TestBuildCampaignName_Region pins the Region segment (#726): the first country nameregion lists,
// so a Madrid, Lisbon or Dublin event is EMEA rather than Global.
func TestBuildCampaignName_Region(t *testing.T) {
	for _, tc := range []struct {
		name string
		geo  []string
		want string
	}{
		{"a Madrid event", []string{"ES", "FR"}, "EMEA"},
		{"Portugal", []string{"PT"}, "EMEA"},
		{"Poland", []string{"PL"}, "EMEA"},
		{"Ireland", []string{"IE"}, "EMEA"},
		{"the first country decides", []string{"DE", "US"}, "EMEA"},
		{"India keeps its own region", []string{"IN"}, "India"},
		{"Malaysia", []string{"MY"}, "APAC"},
		{"Argentina", []string{"AR"}, "LATAM"},
		{"an unlisted country", []string{"ZZ"}, "Global"},
		{"no country", nil, "Global"},
	} {
		name := buildCampaignName(CampaignInput{EventName: "KubeCon Europe", Project: "cncf", Objective: "traffic"}, tc.geo)
		if want := "Events | KubeCon Europe | " + tc.want + " | "; !strings.HasPrefix(name, want) {
			t.Errorf("%s: name = %q, want the prefix %q", tc.name, name, want)
		}
	}
}

func TestValidateRegistrationURL(t *testing.T) {
	if err := validateRegistrationURL("https://events.linuxfoundation.org/x"); err != nil {
		t.Errorf("valid https url errored: %v", err)
	}
	if err := validateRegistrationURL("http://insecure.example"); err == nil {
		t.Errorf("expected error for non-https")
	}
	if err := validateRegistrationURL("not a url"); err == nil {
		t.Errorf("expected error for invalid url")
	}
	// Port-only / empty-hostname authorities parse with a non-empty Host but an
	// empty Hostname(); they must be rejected as invalid destinations.
	for _, raw := range []string{"https://:443", "https://:443/register", "https://", "//events.example.org/x"} {
		if err := validateRegistrationURL(raw); err == nil {
			t.Errorf("expected error for port-only/empty-hostname url %q", raw)
		}
	}
}

func TestBuildCampaignName(t *testing.T) {
	// The Project segment carries the canonical LFX slug (docs/api-catalog.md),
	// so the fixture uses the canonical "cncf" rather than a display label. It is
	// padded with whitespace to prove the builder trims segments: validation
	// TrimSpaces its checks, so " cncf " passes validation, but the attribution
	// pipeline joins the Project segment exactly. The name is the 8-segment
	// convention ending in the Funnel (MoFU) segment.
	name := buildCampaignName(CampaignInput{
		EventName: "Open|Source Summit",
		Project:   " cncf ",
		Objective: "leads",
		StartDate: "2026-08-01",
	}, []string{"DE"})
	want := "Events | Open-Source Summit | EMEA | Leads | Intent | Social | cncf | MoFU"
	if name != want {
		t.Errorf("campaign name = %q, want %q", name, want)
	}

	// buildCampaignName no longer substitutes a placeholder for an omitted Project:
	// CreateCampaign rejects an empty Project up front, so this builder is only ever
	// called with a non-empty caller-supplied slug. Verify the slug is placed
	// verbatim (with '|' sanitized) into the Project segment.
	named := buildCampaignName(CampaignInput{EventName: "Summit", Project: "kubernetes", Objective: "leads"}, []string{"DE"})
	if !strings.Contains(named, "| kubernetes |") {
		t.Errorf("project segment = %q, want the caller-supplied slug 'kubernetes'", named)
	}
}

func TestBuildUTMURL(t *testing.T) {
	u := buildUTMURL(CampaignInput{
		EventName:       "KubeCon EU",
		RegistrationURL: "https://events.example.org/kubecon/",
		HSToken:         "hs-123",
	}, 0)
	if !strings.HasPrefix(u, "https://events.example.org/kubecon?") {
		t.Errorf("utm url = %q (bad base/trailing slash handling)", u)
	}
	for _, want := range []string{"utm_source=meta", "utm_medium=paid-social", "utm_campaign=hs-123", "utm_content=variant-1", "utm_term=kubecon-eu"} {
		if !strings.Contains(u, want) {
			t.Errorf("utm url %q missing %q", u, want)
		}
	}
}

func TestBuildUTMURLPreservesFragment(t *testing.T) {
	u := buildUTMURL(CampaignInput{
		EventName:       "KubeCon EU",
		RegistrationURL: "https://events.example.org/event#register",
		HSToken:         "hs-123",
	}, 0)

	hashIdx := strings.Index(u, "#")
	if hashIdx < 0 {
		t.Fatalf("utm url %q dropped the fragment", u)
	}
	if !strings.HasSuffix(u, "#register") {
		t.Errorf("utm url %q must keep #register at the very end", u)
	}
	// All utm params must land before the fragment, not after it.
	beforeFragment := u[:hashIdx]
	for _, want := range []string{"utm_source=meta", "utm_medium=paid-social", "utm_campaign=hs-123", "utm_content=variant-1", "utm_term=kubecon-eu"} {
		if !strings.Contains(beforeFragment, want) {
			t.Errorf("utm url %q missing %q before the fragment", u, want)
		}
	}
}

func TestBuildUTMURLPreservesExistingQuery(t *testing.T) {
	u := buildUTMURL(CampaignInput{
		EventName:       "KubeCon EU",
		RegistrationURL: "https://events.example.org/e?ref=abc#section",
		HSToken:         "hs-1",
	}, 0)
	if !strings.Contains(u, "ref=abc") {
		t.Errorf("utm url %q dropped the existing query param ref=abc", u)
	}
	if !strings.HasSuffix(u, "#section") {
		t.Errorf("utm url %q must keep #section at the end", u)
	}
}

// TestBuildUTMURLPreservesSlashInQueryValue guards against the whole-string
// TrimRight bug: a query value ending in '/' (e.g. ?redirect=/) must survive.
func TestBuildUTMURLPreservesSlashInQueryValue(t *testing.T) {
	u := buildUTMURL(CampaignInput{
		EventName:       "KubeCon EU",
		RegistrationURL: "https://events.example.org/register?redirect=/",
		HSToken:         "hs-1",
	}, 0)

	parsed, err := url.Parse(u)
	if err != nil {
		t.Fatalf("result url %q did not parse: %v", u, err)
	}
	if got := parsed.Query().Get("redirect"); got != "/" {
		t.Errorf("redirect value = %q, want %q (trailing slash was stripped)", got, "/")
	}
	if !strings.Contains(u, "utm_source=meta") {
		t.Errorf("utm url %q missing utm_source", u)
	}
}

// ---------------------------------------------------------------------------
// CreateCampaign happy path against an httptest server
// ---------------------------------------------------------------------------

func TestCreateCampaignHappyPath(t *testing.T) {
	authCapture := make(chan string, 16)
	campaignCap := newBodyCapture()
	adsetCap := newBodyCapture()
	creativeCap := newBodyCapture()
	adCap := newBodyCapture()
	var creativeCount, adCount int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authCapture <- r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Campaign/ad-set name lookup for reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/act_777"):
			// Account preflight check
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/campaigns"):
			campaignCap.set(decodeBody(t, r))
			_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/adsets"):
			adsetCap.set(decodeBody(t, r))
			_, _ = io.WriteString(w, `{"id":"120200000000456"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/adcreatives"):
			creativeCap.set(decodeBody(t, r))
			n := atomic.AddInt32(&creativeCount, 1)
			_, _ = io.WriteString(w, `{"id":"creative_`+strconv.Itoa(int(n))+`"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ads"):
			adCap.set(decodeBody(t, r))
			n := atomic.AddInt32(&adCount, 1)
			_, _ = io.WriteString(w, `{"id":"ad_`+strconv.Itoa(int(n))+`"}`)
		default:
			t.Errorf("unexpected request: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(
		Credentials{AccessToken: "tok-abc"},
		AccountConfig{AccountID: "act_777", PageID: "987654321", Label: "LF Core", CurrencyOffset: 100},
		WithBaseURL(srv.URL),
		WithClock(fixedMetaClock()),
	)

	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "KubeCon",
		Project:         "tlf",
		RegistrationURL: "https://events.example.org/kubecon",
		Objective:       "traffic",
		GeoTargets:      []string{"US", "DE"},
		// DE is in the EU, so the DSA disclosures are required to create (CheckPublishIdentity).
		DSABeneficiary: "The Linux Foundation",
		DSAPayor:       "The Linux Foundation",
		Budget:         500,
		StartDate:      "2026-08-01",
		EndDate:        "2026-08-31",
		Variants: []AdVariant{
			{PrimaryText: "Join us", Headline: "KubeCon 2026"},
			{PrimaryText: "Register", Headline: "See you there"},
		},
	})
	if err != nil {
		t.Fatalf("CreateCampaign error: %v", err)
	}

	// Read all captures after CreateCampaign has returned (all requests done).
	gotAuth := ""
	for done := false; !done; {
		select {
		case a := <-authCapture:
			gotAuth = a
		default:
			done = true
		}
	}
	campaignBody := campaignCap.get()
	adsetBody := adsetCap.get()
	creativeBody := creativeCap.get()
	adBody := adCap.get()

	if gotAuth != "Bearer tok-abc" {
		t.Errorf("Authorization header = %q", gotAuth)
	}
	if res.CampaignID != "120100000000123" {
		t.Errorf("campaign id = %q, want 120100000000123", res.CampaignID)
	}
	if res.AdSetID != "120200000000456" {
		t.Errorf("adset id = %q, want adset_456", res.AdSetID)
	}
	if res.AdCount != 2 {
		t.Errorf("ad count = %d, want 2", res.AdCount)
	}
	if res.Platform != "meta-ads" {
		t.Errorf("platform = %q", res.Platform)
	}
	if !strings.Contains(res.MetaURL, "act=777") {
		t.Errorf("meta url = %q, want act=777 (act_ stripped)", res.MetaURL)
	}

	// Campaign body assertions.
	if campaignBody["objective"] != "OUTCOME_TRAFFIC" {
		t.Errorf("campaign objective = %v", campaignBody["objective"])
	}
	if campaignBody["status"] != "PAUSED" {
		t.Errorf("campaign status = %v", campaignBody["status"])
	}

	// Ad set body assertions: daily budget in cents, geo filtered.
	if adsetBody["daily_budget"] != float64(50000) {
		t.Errorf("daily_budget = %v, want 50000", adsetBody["daily_budget"])
	}
	if adsetBody["optimization_goal"] != "LINK_CLICKS" {
		t.Errorf("optimization_goal = %v", adsetBody["optimization_goal"])
	}

	// Creative body assertions: object_story_spec.page_id and the UTM link/copy
	// must be present so a regression that drops them is caught. creativeBody is
	// the last (second) variant, "Register"/"See you there".
	if creativeBody == nil {
		t.Fatalf("no creative body captured")
	}
	oss, ok := creativeBody["object_story_spec"].(map[string]any)
	if !ok {
		t.Fatalf("creative object_story_spec missing or wrong type: %v", creativeBody["object_story_spec"])
	}
	if oss["page_id"] != "987654321" {
		t.Errorf("creative object_story_spec.page_id = %v, want 987654321", oss["page_id"])
	}
	linkData, ok := oss["link_data"].(map[string]any)
	if !ok {
		t.Fatalf("creative link_data missing or wrong type: %v", oss["link_data"])
	}
	link, _ := linkData["link"].(string)
	if !strings.Contains(link, "utm_source=meta") {
		t.Errorf("creative link = %q, want UTM link with utm_source=meta", link)
	}
	if !strings.HasPrefix(link, "https://events.example.org/kubecon") {
		t.Errorf("creative link = %q, want registration URL base", link)
	}
	if linkData["message"] != "Register" {
		t.Errorf("creative link_data.message = %v, want 'Register'", linkData["message"])
	}
	if linkData["name"] != "See you there" {
		t.Errorf("creative link_data.name = %v, want 'See you there'", linkData["name"])
	}

	// Ad body assertions: adset_id and creative_id must wire the ad to the ad set
	// and creative just created.
	if adBody == nil {
		t.Fatalf("no ad body captured")
	}
	if adBody["adset_id"] != "120200000000456" {
		t.Errorf("ad adset_id = %v, want adset_456", adBody["adset_id"])
	}
	creative, ok := adBody["creative"].(map[string]any)
	if !ok {
		t.Fatalf("ad creative field missing or wrong type: %v", adBody["creative"])
	}
	if creative["creative_id"] != "creative_2" {
		t.Errorf("ad creative.creative_id = %v, want creative_2", creative["creative_id"])
	}
}

// metaFieldServer stands up an httptest server that captures the ad-set and
// creative request bodies for the Instagram/DSA field tests below. It mirrors the
// happy-path handler but only keeps the two bodies those assertions need.
func metaFieldServer(t *testing.T, adsetCap, creativeCap *bodyCapture) *httptest.Server {
	t.Helper()
	var creativeCount, adCount int32
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/act_777"):
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/adsets"):
			adsetCap.set(decodeBody(t, r))
			_, _ = io.WriteString(w, `{"id":"120200000000456"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/adcreatives"):
			creativeCap.set(decodeBody(t, r))
			n := atomic.AddInt32(&creativeCount, 1)
			_, _ = io.WriteString(w, `{"id":"creative_`+strconv.Itoa(int(n))+`"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ads"):
			n := atomic.AddInt32(&adCount, 1)
			_, _ = io.WriteString(w, `{"id":"ad_`+strconv.Itoa(int(n))+`"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func metaFieldInput() CampaignInput {
	return CampaignInput{
		EventName:       "KubeCon",
		Project:         "tlf",
		RegistrationURL: "https://events.example.org/kubecon",
		Objective:       "traffic",
		GeoTargets:      []string{"US"},
		Budget:          500,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "Join us", Headline: "KubeCon 2026"}},
	}
}

// TestCreateCampaignBindsInstagramAndDSAFields verifies that when the launch config
// supplies the Instagram account and the EU DSA advertiser/payer disclosures, they
// reach Meta at the right level: instagram_user_id as a top-level adcreative field
// (sibling to object_story_spec, not nested in it), and dsa_beneficiary/dsa_payor on
// the ad set. These are exactly the two fields whose absence made the ad
// unpublishable ("Please add Instagram account" / "Please add Advertiser"/"Payer").
func TestCreateCampaignBindsInstagramAndDSAFields(t *testing.T) {
	adsetCap := newBodyCapture()
	creativeCap := newBodyCapture()
	srv := metaFieldServer(t, adsetCap, creativeCap)
	defer srv.Close()

	c := NewClient(
		Credentials{AccessToken: "tok"},
		AccountConfig{AccountID: "act_777", PageID: "987654321", CurrencyOffset: 100},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()),
	)

	in := metaFieldInput()
	in.InstagramUserID = "  17841400000000000  " // padded: must be trimmed before send
	in.DSABeneficiary = "The Linux Foundation"
	in.DSAPayor = "LF Projects, LLC"
	if _, err := c.CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign error: %v", err)
	}

	adsetBody := adsetCap.get()
	if adsetBody["dsa_beneficiary"] != "The Linux Foundation" {
		t.Errorf("adset dsa_beneficiary = %v, want 'The Linux Foundation'", adsetBody["dsa_beneficiary"])
	}
	if adsetBody["dsa_payor"] != "LF Projects, LLC" {
		t.Errorf("adset dsa_payor = %v, want 'LF Projects, LLC'", adsetBody["dsa_payor"])
	}
	// The two disclosures carry DISTINCT values on purpose. Under the DSA the beneficiary
	// and the payer are legally different roles and are routinely different entities (an LF
	// project as beneficiary, LF Projects as payer), so a transposition in the binding is a
	// real defect that reaches a regulated ad set. With both set to the same literal the
	// swap is unobservable and this test passes against transposed code.
	if adsetBody["dsa_beneficiary"] == adsetBody["dsa_payor"] {
		t.Error("dsa_beneficiary and dsa_payor hold the same value; the fixture must keep them " +
			"distinct or a beneficiary/payor transposition cannot be detected")
	}

	creativeBody := creativeCap.get()
	if creativeBody["instagram_user_id"] != "17841400000000000" {
		t.Errorf("creative instagram_user_id = %v, want trimmed '17841400000000000'", creativeBody["instagram_user_id"])
	}
	// instagram_user_id must be top-level, NOT nested inside object_story_spec.
	if oss, ok := creativeBody["object_story_spec"].(map[string]any); ok {
		if _, nested := oss["instagram_user_id"]; nested {
			t.Errorf("instagram_user_id must not be nested inside object_story_spec")
		}
	}
}

// TestCreateCampaignOmitsInstagramAndDSAWhenUnset verifies the fields are absent from
// the payloads when not configured, so Facebook-only / non-regulated flows are
// unchanged and Meta never receives an empty-string value it would reject.
func TestCreateCampaignOmitsInstagramAndDSAWhenUnset(t *testing.T) {
	adsetCap := newBodyCapture()
	creativeCap := newBodyCapture()
	srv := metaFieldServer(t, adsetCap, creativeCap)
	defer srv.Close()

	c := NewClient(
		Credentials{AccessToken: "tok"},
		AccountConfig{AccountID: "act_777", PageID: "987654321", CurrencyOffset: 100},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()),
	)

	// InstagramUserID/DSABeneficiary/DSAPayor left as whitespace-only: must be treated
	// as absent, not sent as blank strings.
	in := metaFieldInput()
	in.InstagramUserID = "   "
	in.DSABeneficiary = "\t"
	in.DSAPayor = "  "
	if _, err := c.CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign error: %v", err)
	}

	adsetBody := adsetCap.get()
	if _, ok := adsetBody["dsa_beneficiary"]; ok {
		t.Errorf("adset dsa_beneficiary present but should be omitted: %v", adsetBody["dsa_beneficiary"])
	}
	if _, ok := adsetBody["dsa_payor"]; ok {
		t.Errorf("adset dsa_payor present but should be omitted: %v", adsetBody["dsa_payor"])
	}
	creativeBody := creativeCap.get()
	if _, ok := creativeBody["instagram_user_id"]; ok {
		t.Errorf("creative instagram_user_id present but should be omitted: %v", creativeBody["instagram_user_id"])
	}
}

// TestCreateCampaignNormalizesEventName verifies that a padded EventName is
// trimmed for ALL generated names and the UTM term — not just the campaign name
// (which trims internally). A raw " KubeCon EU " would otherwise leak into the
// ad-set/creative/ad names and produce a malformed utm_term=-kubecon-eu-.
func TestCreateCampaignNormalizesEventName(t *testing.T) {
	adsetCap := newBodyCapture()
	creativeCap := newBodyCapture()
	adCap := newBodyCapture()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			adsetCap.set(decodeBody(t, r))
			_, _ = io.WriteString(w, `{"id":"120200000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			creativeCap.set(decodeBody(t, r))
			_, _ = io.WriteString(w, `{"id":"creative_1"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			adCap.set(decodeBody(t, r))
			_, _ = io.WriteString(w, `{"id":"ad_1"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"},
		AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	if _, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "  KubeCon EU  ", Project: "tlf", Objective: "traffic",
		// Padded RegistrationURL: validation trims its own copy, but buildUTMURL
		// reads in.RegistrationURL directly — CreateCampaign must trim it in place
		// so the creative click URL is built from the clean base, not " https...".
		RegistrationURL: "  https://x.example.org/e  ", GeoTargets: []string{"US"},
		Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	}); err != nil {
		t.Fatalf("CreateCampaign error: %v", err)
	}

	// Drain each capture ONCE (get() consumes the buffered value).
	adsetBody := adsetCap.get()
	creativeBody := creativeCap.get()
	adBody := adCap.get()

	// Ad-set name uses the trimmed event name (no leading/trailing spaces around
	// the " - Traffic" join).
	if got, _ := adsetBody["name"].(string); got != "KubeCon EU - Traffic" {
		t.Errorf("ad set name = %q, want %q", got, "KubeCon EU - Traffic")
	}
	// Creative name uses the trimmed event name.
	if got, _ := creativeBody["name"].(string); got != "KubeCon EU - Variant 1" {
		t.Errorf("creative name = %q, want %q", got, "KubeCon EU - Variant 1")
	}
	// Ad name uses the trimmed event name.
	if got, _ := adBody["name"].(string); got != "KubeCon EU - Ad 1" {
		t.Errorf("ad name = %q, want %q", got, "KubeCon EU - Ad 1")
	}
	// UTM term is derived from the trimmed name: no leading/trailing dash.
	oss, _ := creativeBody["object_story_spec"].(map[string]any)
	linkData, _ := oss["link_data"].(map[string]any)
	link, _ := linkData["link"].(string)
	if !strings.Contains(link, "utm_term=kubecon-eu") {
		t.Errorf("creative link = %q, want clean utm_term=kubecon-eu", link)
	}
	// The padded RegistrationURL was trimmed in place: the creative link must start
	// with the clean base, never a leading space or an unparseable " https".
	if !strings.HasPrefix(link, "https://x.example.org/e") {
		t.Errorf("creative link = %q, want it to start with the trimmed base URL", link)
	}
	if strings.Contains(link, "utm_term=-kubecon") || strings.Contains(link, "kubecon-eu-&") || strings.Contains(link, "kubecon-eu-#") {
		t.Errorf("creative link = %q, want no leading/trailing dash in utm_term", link)
	}
}

// TestCreateCampaignAdSetFailureReturnsPartialResult verifies that when the ad
// set POST fails AFTER the campaign was already created, CreateCampaign returns
// a non-nil partial CampaignResult carrying the orphaned campaign's ID (so a
// caller can reconcile/clean up without parsing the error string) alongside the
// error.
func TestCreateCampaignAdSetFailureReturnsPartialResult(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/act_777") && strings.Contains(r.URL.RawQuery, "account_status"):
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000777"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/adsets"):
			// Ad set creation fails after the campaign already exists.
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"bad targeting","type":"OAuthException","code":100}}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(
		Credentials{AccessToken: "tok-abc"},
		AccountConfig{AccountID: "act_777", PageID: "987654321", CurrencyOffset: 100},
		WithBaseURL(srv.URL),
		WithClock(fixedMetaClock()),
	)

	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "KubeCon",
		Project:         "tlf",
		RegistrationURL: "https://events.example.org/kubecon",
		Objective:       "traffic",
		GeoTargets:      []string{"US"},
		Budget:          500,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "Join us", Headline: "KubeCon 2026"}},
	})
	if err == nil {
		t.Fatal("expected an error when ad set creation fails")
	}
	if res == nil {
		t.Fatal("expected a non-nil partial result carrying the orphaned campaign ID, got nil")
	}
	if res.CampaignID != "120100000000777" {
		t.Errorf("partial result CampaignID = %q, want camp_orphan", res.CampaignID)
	}
	if res.AdSetID != "" {
		t.Errorf("partial result AdSetID = %q, want empty (ad set was never created)", res.AdSetID)
	}
	if res.AdCount != 0 {
		t.Errorf("partial result AdCount = %d, want 0", res.AdCount)
	}
}

// TestCreateCampaignAdSetAmbiguousIsUnconfirmed verifies that an AMBIGUOUS ad-set
// failure (a 5xx — Meta may have committed the ad set) is worded UNCONFIRMED with
// verify-before-retry, NOT a definite "failed", so a caller does not blind-retry
// into a duplicate ad set. Mirrors the campaign/ad-create ambiguity handling.
func TestCreateCampaignAdSetAmbiguousIsUnconfirmed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/act_777") && strings.Contains(r.URL.RawQuery, "account_status"):
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000777"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/adsets"):
			// 5xx — Meta may have committed the ad set before erroring.
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"upstream","type":"OAuthException","code":2}}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(
		Credentials{AccessToken: "tok-abc"},
		AccountConfig{AccountID: "act_777", PageID: "987654321", CurrencyOffset: 100},
		WithBaseURL(srv.URL),
		WithClock(fixedMetaClock()),
	)
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "KubeCon", Project: "tlf",
		RegistrationURL: "https://events.example.org/kubecon", Objective: "traffic",
		GeoTargets: []string{"US"}, Budget: 500, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "Join us", Headline: "KubeCon 2026"}},
	})
	if err == nil {
		t.Fatal("expected an error when ad set creation returns 5xx")
	}
	if res == nil || res.CampaignID != "120100000000777" {
		t.Fatalf("expected a partial result carrying the orphaned campaign id, got %+v", res)
	}
	// The error must convey UNCONFIRMED, not a definite "failed".
	if !strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("ambiguous ad-set 5xx must be UNCONFIRMED, got: %v", err)
	}
	if strings.Contains(err.Error(), "ad set creation failed") {
		t.Errorf("ambiguous ad-set 5xx must not read as a definite failure: %v", err)
	}
}

// TestCreateCampaignAdSetNoIDIsUnconfirmed verifies a 2xx ad-set create with no id
// is UNCONFIRMED (Meta may have created it), not a definite "returned no ad set ID"
// — same duplicate-avoidance as the campaign/ad and twitter no-id paths.
func TestCreateCampaignAdSetNoIDIsUnconfirmed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/act_777") && strings.Contains(r.URL.RawQuery, "account_status"):
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000777"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/adsets"):
			_, _ = io.WriteString(w, `{}`) // 2xx, no id
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(
		Credentials{AccessToken: "tok-abc"},
		AccountConfig{AccountID: "act_777", PageID: "987654321", CurrencyOffset: 100},
		WithBaseURL(srv.URL),
		WithClock(fixedMetaClock()),
	)
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "KubeCon", Project: "tlf",
		RegistrationURL: "https://events.example.org/kubecon", Objective: "traffic",
		GeoTargets: []string{"US"}, Budget: 500, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "Join us", Headline: "KubeCon 2026"}},
	})
	if err == nil {
		t.Fatal("expected an error when the ad set returns a 2xx with no id")
	}
	if res == nil || res.CampaignID != "120100000000777" {
		t.Fatalf("expected a partial result carrying the orphaned campaign id, got %+v", res)
	}
	if !strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("2xx ad-set with no id must be UNCONFIRMED, got: %v", err)
	}
	if strings.Contains(err.Error(), "returned no ad set ID") && !strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("2xx ad-set with no id must not read as a definite failure: %v", err)
	}
}

// TestCreateCampaignNoIDReturnsPartial verifies a 2xx campaign create with no id
// returns a partial result carrying the campaign name (reconcilable by name), not
// a bare (nil, err).
func TestCreateCampaignNoIDReturnsPartial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{}`) // 2xx, no id
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", Objective: "traffic",
		RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
		Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil {
		t.Fatal("expected an error for a campaign with no id")
	}
	if res == nil || res.CampaignName == "" {
		t.Fatalf("expected a partial result with the campaign name, got %+v", res)
	}
	if res.CampaignID != "" {
		t.Errorf("CampaignID = %q, want empty", res.CampaignID)
	}
}

// TestCreateCampaignAmbiguousCampaignCreateReturnsPartial verifies that a 5xx on
// the campaign POST (an AMBIGUOUS outcome — Meta may have committed the create)
// yields a NON-NIL partial result carrying the campaign name and an UNCONFIRMED
// step, rather than (nil, err) that would discard the reconcilable name.
func TestCreateCampaignAmbiguousCampaignCreateReturnsPartial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			// 5xx: an ambiguous failure that may have committed the create.
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"internal","type":"OAuthException","code":1}}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "KubeCon", Project: "tlf", Objective: "traffic",
		RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
		Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil {
		t.Fatal("expected an error for an ambiguous 5xx campaign create")
	}
	if res == nil || res.CampaignName == "" {
		t.Fatalf("expected a non-nil partial result carrying the campaign name, got %+v", res)
	}
	if res.CampaignID != "" {
		t.Errorf("CampaignID = %q, want empty (id was never read)", res.CampaignID)
	}
	if !anyStepContains(res.Steps, "UNCONFIRMED") {
		t.Errorf("expected an UNCONFIRMED step, got %v", res.Steps)
	}
}

// TestCreateCampaignAmbiguousTransportReturnsPartial verifies that a transport
// timeout on the campaign POST (also AMBIGUOUS) yields a partial result with the
// campaign name and an UNCONFIRMED step.
func TestCreateCampaignAmbiguousTransportReturnsPartial(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/campaigns") {
			// A mid-flight timeout (not a pre-send dial error) is ambiguous.
			return nil, &url.Error{
				Op:  "Post",
				URL: req.URL.String(),
				Err: fmt.Errorf("net/http: request canceled (Client.Timeout exceeded while awaiting headers): %w", context.DeadlineExceeded),
			}
		}
		body := `{"name":"x","currency":"USD"}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "KubeCon", Project: "tlf", Objective: "traffic",
		RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
		Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil {
		t.Fatal("expected an error for an ambiguous transport timeout on campaign create")
	}
	if res == nil || res.CampaignName == "" {
		t.Fatalf("expected a non-nil partial result carrying the campaign name, got %+v", res)
	}
	if !anyStepContains(res.Steps, "UNCONFIRMED") {
		t.Errorf("expected an UNCONFIRMED step, got %v", res.Steps)
	}
}

// TestCreateCampaign4xxCampaignCreateReturnsNoPartial verifies that a clear 4xx
// on the campaign POST (nothing was created) still returns (nil, err) with no
// partial result — the non-ambiguous path is unchanged.
func TestCreateCampaign4xxCampaignCreateReturnsNoPartial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"bad name","type":"OAuthException","code":100}}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", Objective: "traffic",
		RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
		Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil {
		t.Fatal("expected an error for a 4xx campaign create")
	}
	if res != nil {
		t.Errorf("expected NO partial result for a definite 4xx (nothing created), got %+v", res)
	}
}

// TestDisplayMetaUTMURLStripsSecretsAndFragment verifies displayMetaUTMURL drops
// a caller ?token=... query, any fragment, and any userinfo — keeping only the
// generated utm_* params. The secret is composed at RUNTIME so a literal never
// appears in the test source (secretlint/gitleaks).
func TestDisplayMetaUTMURLStripsSecretsAndFragment(t *testing.T) {
	secret := "s3cr" + "et-" + "abc123" // composed at runtime, not a literal
	in := CampaignInput{
		EventName:       "KubeCon",
		RegistrationURL: "https://events.example.org/register?token=" + secret + "&ref=x#section-tickets",
	}
	got := displayMetaUTMURL(in, 0)
	if strings.Contains(got, secret) {
		t.Errorf("display URL %q leaked the secret token", got)
	}
	if strings.Contains(got, "ref=x") {
		t.Errorf("display URL %q kept a caller query param; only utm_* should survive", got)
	}
	if strings.Contains(got, "#") || strings.Contains(got, "section-tickets") {
		t.Errorf("display URL %q kept the fragment", got)
	}
	if !strings.Contains(got, "utm_source=meta") || !strings.Contains(got, "utm_content=variant-1") {
		t.Errorf("display URL %q missing the generated utm_* params", got)
	}
	// The REAL click URL (buildUTMURL) must still carry the caller's full query.
	real := buildUTMURL(in, 0)
	if !strings.Contains(real, secret) {
		t.Errorf("real click URL %q must preserve the caller's token; it is the ad destination", real)
	}

	// Userinfo is stripped even when present (displayMetaUTMURL is defensive; the
	// URL is composed at runtime so no literal user:pass@ appears in source).
	inUser := CampaignInput{EventName: "E", RegistrationURL: urlWithUserinfo("https", "u", "p", "events.example.org/register?token="+secret)}
	gotUser := displayMetaUTMURL(inUser, 0)
	if strings.Contains(gotUser, "u:p@") || strings.Contains(gotUser, secret) {
		t.Errorf("display URL %q leaked userinfo or secret", gotUser)
	}
}

// TestCreateCampaignSuccessStepsHideSecret verifies a fully-successful
// CreateCampaign records the SANITIZED display URL in Steps, so a caller
// ?token=... secret never reaches the (persisted/logged) Steps.
func TestCreateCampaignSuccessStepsHideSecret(t *testing.T) {
	secret := "s3cr" + "et-" + "xyz789"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			_, _ = io.WriteString(w, `{"id":"120200000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			_, _ = io.WriteString(w, `{"id":"cr_1"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad_1"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "KubeCon", Project: "tlf", Objective: "traffic",
		RegistrationURL: "https://events.example.org/register?token=" + secret,
		GeoTargets:      []string{"US"},
		Budget:          10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if res.AdCount != 1 {
		t.Fatalf("ad count = %d, want 1", res.AdCount)
	}
	for _, s := range res.Steps {
		if strings.Contains(s, secret) {
			t.Errorf("Steps leaked the caller secret: %q", s)
		}
	}
}

// TestCreateCampaignAllGeosInvalidNamesThem verifies the all-invalid-geo error
// names the dropped codes (the discarded "Geo targets dropped" step otherwise
// hides them).
func TestCreateCampaignAllGeosInvalidNamesThem(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			t.Errorf("no POST should happen when all geos are invalid: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", Objective: "traffic",
		RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"IR", "ZZ"},
		Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "no usable geo targets") {
		t.Fatalf("err = %v, want 'no usable geo targets'", err)
	}
	if !strings.Contains(err.Error(), "IR") || !strings.Contains(err.Error(), "ZZ") {
		t.Errorf("error should name the dropped geos IR and ZZ, got: %v", err)
	}
}

// TestCreateCampaign_GeoRefusalsBeforeAnyRequest pins issue #208 for Meta's two geo
// refusals: both are decided from the caller's GeoTargets and static tables alone, so they run
// before the account preflight GET — zero requests — and are domain.PreflightRefusal values the
// async job may report verbatim. A dropped entry is caller text, so it is shown only through
// domain.CallerValue: an over-long or URL-shaped value is withheld, not echoed.
func TestCreateCampaign_GeoRefusalsBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		geos []string
		want string
	}{
		{
			name: "no usable geo targets",
			geos: []string{"IR", "zz", "https://evil.example/?token=SECRET"},
			want: `no usable geo targets: all supplied geos are invalid or ineligible for Meta ads targeting (dropped: "IR", "ZZ", (value withheld)) — refusing to silently fall back to US`,
		},
		{
			name: "all regulated",
			geos: []string{"SG", "kr"},
			want: "meta campaign skipped: all selected geo targets (SG, KR) are regulated and excluded from API targeting; supply at least one eligible (non-regulated) geo target",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"name":"x","account_status":1,"currency":"USD"}`)
			}))
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
			res, err := c.CreateCampaign(context.Background(), CampaignInput{
				EventName: "E", Project: "tlf", Objective: "traffic",
				RegistrationURL: "https://x.example.org/e", GeoTargets: tc.geos,
				Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
				Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
			})
			if err == nil {
				t.Fatalf("CreateCampaign succeeded; want the %s refusal", tc.name)
			}
			if res != nil {
				t.Errorf("a pre-send refusal must return a nil result, got %+v", res)
			}
			if n := requests.Load(); n != 0 {
				t.Errorf("%d upstream request(s) were sent before the geo refusal; want 0", n)
			}
			msg, ok := domain.AsPreflightRefusal(err)
			if !ok {
				t.Fatalf("the geo refusal is not a domain.PreflightRefusal; err = %v", err)
			}
			if msg != tc.want {
				t.Errorf("refusal = %q\nwant      %q", msg, tc.want)
			}
		})
	}
}

// TestCreateCampaignWhitespaceOnlyGeosDefaultToUS verifies that geo targets
// consisting solely of blank entries are treated like no geos (a legitimate US
// default), NOT as an explicit request that errors with an empty "(dropped: )".
func TestCreateCampaignWhitespaceOnlyGeosDefaultToUS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			_, _ = io.WriteString(w, `{"id":"120200000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			_, _ = io.WriteString(w, `{"id":"creative_1"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad_1"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", Objective: "traffic",
		RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"   ", ""},
		Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err != nil {
		t.Fatalf("whitespace-only geos should default to US, got err: %v", err)
	}
	if res == nil || res.CampaignID == "" {
		t.Fatalf("expected a created campaign, got %+v", res)
	}
	for _, s := range res.Steps {
		if strings.Contains(s, "dropped") {
			t.Errorf("no 'dropped' step expected for blank-only geos, got: %q", s)
		}
	}
}

// TestCreateCampaignPartialVariantErrorsWithIndex verifies a variant missing
// primary text or headline is rejected by NAME (1-based index) rather than
// silently dropped, which would renumber the surviving variants.
func TestCreateCampaignPartialVariantErrorsWithIndex(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			t.Errorf("no POST should happen when a variant is invalid: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", Objective: "traffic",
		RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
		Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{
			{PrimaryText: "p", Headline: "h"},
			{PrimaryText: "p2", Headline: ""}, // second variant missing headline
		},
	})
	if err == nil || !strings.Contains(err.Error(), "variant 2") {
		t.Fatalf("err = %v, want an error naming 'variant 2'", err)
	}
}

func TestCreateCampaignLifetimeBudget(t *testing.T) {
	adsetCap := newBodyCapture()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "account_status"):
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000001"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/adsets"):
			adsetCap.set(decodeBody(t, r))
			_, _ = io.WriteString(w, `{"id":"120200000000001"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/adcreatives"):
			_, _ = io.WriteString(w, `{"id":"creative_1"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad_1"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(
		Credentials{AccessToken: "tok"},
		AccountConfig{AccountID: "act_777", PageID: "987654321", CurrencyOffset: 100},
		WithBaseURL(srv.URL),
		WithClock(fixedMetaClock()),
	)
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "KubeCon",
		Project:         "tlf",
		RegistrationURL: "https://events.example.org/kubecon",
		Objective:       "traffic",
		GeoTargets:      []string{"US"},
		Budget:          500,
		LifetimeBudget:  true,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "Join us", Headline: "KubeCon 2026"}},
	})
	if err != nil {
		t.Fatalf("CreateCampaign error: %v", err)
	}
	adsetBody := adsetCap.get()
	if adsetBody["lifetime_budget"] != float64(50000) {
		t.Errorf("lifetime_budget = %v, want 50000", adsetBody["lifetime_budget"])
	}
	if _, ok := adsetBody["daily_budget"]; ok {
		t.Errorf("daily_budget should be absent when LifetimeBudget is set, got %v", adsetBody["daily_budget"])
	}
}

// TestCreateCampaignCurrencyOffset verifies budget conversion honors the ad
// account's minor-unit offset instead of a hardcoded ×100: a zero-decimal
// currency (JPY, offset 1) must NOT be multiplied by 100, and an explicit offset
// of 100 scales an account-currency amount to minor units. An UNSET (zero) offset
// is fetched from the account preflight instead (see
// TestCreateCampaignUsesPreflightCurrencyOffset), and rejected before mutation
// when the preflight cannot supply it (see
// TestCreateCampaignRejectsUnsetOffsetWhenPreflightOmitsIt); a NEGATIVE offset is
// rejected (see TestCreateCampaignRejectsNegativeCurrencyOffset).
func TestCreateCampaignCurrencyOffset(t *testing.T) {
	newSrv := func(cap *bodyCapture) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
				// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
				_, _ = io.WriteString(w, `{"data":[]}`)
			case r.Method == http.MethodGet:
				_, _ = io.WriteString(w, `{"name":"x"}`)
			case strings.HasSuffix(r.URL.Path, "/campaigns"):
				_, _ = io.WriteString(w, `{"id":"120100000000001"}`)
			case strings.HasSuffix(r.URL.Path, "/adsets"):
				cap.set(decodeBody(t, r))
				_, _ = io.WriteString(w, `{"id":"120200000000001"}`)
			case strings.HasSuffix(r.URL.Path, "/adcreatives"):
				_, _ = io.WriteString(w, `{"id":"creative_1"}`)
			case strings.HasSuffix(r.URL.Path, "/ads"):
				_, _ = io.WriteString(w, `{"id":"ad_1"}`)
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
	}
	input := func(budget float64) CampaignInput {
		return CampaignInput{
			EventName:       "E",
			Project:         "tlf",
			Objective:       "traffic",
			RegistrationURL: "https://x.example.org/e",
			GeoTargets:      []string{"US"},
			Budget:          budget,
			StartDate:       "2026-08-01",
			EndDate:         "2026-08-31",
			Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
		}
	}

	// JPY account: the budget is denominated in the ACCOUNT's currency (¥, no FX
	// done by the client). With offset 1, a ¥5000 budget stays 5000 minor units,
	// NOT 500000. A hardcoded ×100 would over-send this account 100×.
	t.Run("jpy offset 1 does not multiply by 100", func(t *testing.T) {
		cap := newBodyCapture()
		srv := newSrv(cap)
		defer srv.Close()
		c := NewClient(
			Credentials{AccessToken: "t"},
			AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 1},
			WithBaseURL(srv.URL), WithClock(fixedMetaClock()),
		)
		if _, err := c.CreateCampaign(context.Background(), input(5000)); err != nil {
			t.Fatalf("CreateCampaign error: %v", err)
		}
		if got := cap.get()["daily_budget"]; got != float64(5000) {
			t.Errorf("daily_budget = %v, want 5000 (offset 1, no ×100)", got)
		}
	})

	// Explicit offset 100: a 500 account-currency budget (e.g. $500 for a USD
	// account) becomes 50000 minor units.
	t.Run("explicit offset 100 scales x100 to account-currency amount", func(t *testing.T) {
		cap := newBodyCapture()
		srv := newSrv(cap)
		defer srv.Close()
		c := NewClient(
			Credentials{AccessToken: "t"},
			AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
			WithBaseURL(srv.URL), WithClock(fixedMetaClock()),
		)
		if _, err := c.CreateCampaign(context.Background(), input(500)); err != nil {
			t.Fatalf("CreateCampaign error: %v", err)
		}
		if got := cap.get()["daily_budget"]; got != float64(50000) {
			t.Errorf("daily_budget = %v, want 50000 (offset 100)", got)
		}
	})
}

// TestCreateCampaignRejectsNegativeCurrencyOffset verifies a NEGATIVE offset is
// rejected before any mutating call (it's malformed). An unset (zero) offset is
// resolved from the account preflight — see
// TestCreateCampaignUsesPreflightCurrencyOffset.
func TestCreateCampaignRejectsNegativeCurrencyOffset(t *testing.T) {
	srv := noPostServer(t)
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"},
		AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: -1},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", RegistrationURL: "https://x.example.org/e",
		GeoTargets: []string{"US"}, Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "must not be negative") {
		t.Fatalf("err = %v, want it to reject a negative CurrencyOffset", err)
	}
}

// TestCreateCampaignRejectsUnsetOffsetWhenPreflightOmitsIt verifies that when
// CurrencyOffset is unset (0) AND the account preflight succeeds but does NOT
// return a usable currency code, CreateCampaign fails BEFORE any mutating call
// rather than guessing 100. Defaulting to 100 would silently encode a zero-decimal
// -currency (JPY/KRW/CLP) budget 100× too high, and a warning step after resource
// creation cannot prevent that budget from being activated. noPostServer returns
// {"name":"x"} — no currency field — so the offset can't be derived.
func TestCreateCampaignRejectsUnsetOffsetWhenPreflightOmitsIt(t *testing.T) {
	srv := noPostServer(t)
	defer srv.Close()

	// CurrencyOffset omitted (0); preflight body carries no currency code.
	c := NewClient(Credentials{AccessToken: "t"},
		AccountConfig{AccountID: "act_1", PageID: "100"},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", RegistrationURL: "https://x.example.org/e",
		GeoTargets: []string{"US"}, Budget: 5, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "unsupported or missing currency code") {
		t.Fatalf("err = %v, want it to reject an undeterminable offset before mutation", err)
	}
}

// TestCreateCampaignRejectsUnsetOffsetWhenPreflightFails verifies that when
// CurrencyOffset is unset (0) AND the account preflight FAILS, CreateCampaign
// fails BEFORE any mutating call (no POST) rather than guessing 100 — the offset
// cannot be determined, so encoding a budget would be unsafe.
func TestCreateCampaignRejectsUnsetOffsetWhenPreflightFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			t.Errorf("unexpected POST to %s: offset resolution should fail first", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		// Preflight GET fails.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"message":"account lookup failed"}}`)
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"},
		AccountConfig{AccountID: "act_1", PageID: "100"},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", RegistrationURL: "https://x.example.org/e",
		GeoTargets: []string{"US"}, Budget: 5, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "could not determine the account currency") {
		t.Fatalf("err = %v, want it to reject an undeterminable offset (preflight failed) before mutation", err)
	}
}

// TestCreateCampaignUsesPreflightCurrencyOffset verifies that when CurrencyOffset
// is unset (0), the offset DERIVED from the ISO currency code returned by the
// account preflight is used to encode the budget — and, crucially, a zero-decimal
// currency (JPY, offset 1) does NOT get multiplied by 100. With JPY, a ¥5000
// budget stays 5000 minor units; with USD it scales ×100.
func TestCreateCampaignUsesPreflightCurrencyOffset(t *testing.T) {
	cases := []struct {
		name      string
		currency  string
		budget    float64
		wantMinor float64
	}{
		{"jpy preflight code derives offset 1, no ×100", "JPY", 5000, 5000},
		{"usd preflight code derives offset 100, scales ×100", "USD", 500, 50000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adsetCap := newBodyCapture()
			currency := tc.currency
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
					// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
					_, _ = io.WriteString(w, `{"data":[]}`)
				case r.Method == http.MethodGet:
					// Preflight returns the account ISO currency code (NOT a
					// currency_offset field — the AdAccount node does not expose one).
					_, _ = io.WriteString(w, `{"name":"x","account_status":1,"currency":"`+currency+`"}`)
				case strings.HasSuffix(r.URL.Path, "/campaigns"):
					_, _ = io.WriteString(w, `{"id":"120100000000001"}`)
				case strings.HasSuffix(r.URL.Path, "/adsets"):
					adsetCap.set(decodeBody(t, r))
					_, _ = io.WriteString(w, `{"id":"120200000000001"}`)
				case strings.HasSuffix(r.URL.Path, "/adcreatives"):
					_, _ = io.WriteString(w, `{"id":"creative_1"}`)
				case strings.HasSuffix(r.URL.Path, "/ads"):
					_, _ = io.WriteString(w, `{"id":"ad_1"}`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			// CurrencyOffset intentionally omitted (0): must be derived from the
			// preflight currency code.
			c := NewClient(Credentials{AccessToken: "t"},
				AccountConfig{AccountID: "act_1", PageID: "100"},
				WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
			if _, err := c.CreateCampaign(context.Background(), CampaignInput{
				EventName: "E", Project: "tlf", Objective: "traffic",
				RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
				Budget: tc.budget, StartDate: "2026-08-01", EndDate: "2026-08-31",
				Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
			}); err != nil {
				t.Fatalf("CreateCampaign error: %v", err)
			}
			if got := adsetCap.get()["daily_budget"]; got != tc.wantMinor {
				t.Errorf("daily_budget = %v, want %v (preflight currency %s)", got, tc.wantMinor, tc.currency)
			}
		})
	}
}

// TestCreateCampaignExplicitOffsetMustMatchPreflightCurrency verifies the
// override-consistency rule: when the preflight returns a recognized currency, an
// explicit AccountConfig.CurrencyOffset that CONFLICTS with that currency's true
// offset is REJECTED before any mutation (a stale override would mis-scale the
// budget), while an override that AGREES with the preflight currency is accepted.
func TestCreateCampaignExplicitOffsetMustMatchPreflightCurrency(t *testing.T) {
	newSrv := func(currency string, adsetCap *bodyCapture, postCount *int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
				// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
				_, _ = io.WriteString(w, `{"data":[]}`)
			case r.Method == http.MethodGet:
				_, _ = io.WriteString(w, `{"name":"x","currency":"`+currency+`"}`)
			case strings.HasSuffix(r.URL.Path, "/campaigns"):
				atomic.AddInt32(postCount, 1)
				_, _ = io.WriteString(w, `{"id":"120100000000001"}`)
			case strings.HasSuffix(r.URL.Path, "/adsets"):
				atomic.AddInt32(postCount, 1)
				adsetCap.set(decodeBody(t, r))
				_, _ = io.WriteString(w, `{"id":"120200000000001"}`)
			case strings.HasSuffix(r.URL.Path, "/adcreatives"):
				_, _ = io.WriteString(w, `{"id":"creative_1"}`)
			case strings.HasSuffix(r.URL.Path, "/ads"):
				_, _ = io.WriteString(w, `{"id":"ad_1"}`)
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
	}
	input := CampaignInput{
		EventName: "E", Project: "tlf", Objective: "traffic",
		RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
		Budget: 5000, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	}

	// Conflicting override (1) vs a USD account (true offset 100): rejected before
	// any POST.
	var postCount int32
	srv := newSrv("USD", newBodyCapture(), &postCount)
	c := NewClient(Credentials{AccessToken: "t"},
		AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 1},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), input)
	if err == nil || !strings.Contains(err.Error(), "conflicts with the account's currency") {
		t.Errorf("conflicting override: err = %v, want a currency-conflict rejection", err)
	}
	if n := atomic.LoadInt32(&postCount); n != 0 {
		t.Errorf("conflicting override made %d POSTs, want 0 (reject before mutation)", n)
	}
	srv.Close()

	// Agreeing override (100) vs a USD account: accepted, budget scaled ×100.
	adsetCap := newBodyCapture()
	var postCount2 int32
	srv2 := newSrv("USD", adsetCap, &postCount2)
	defer srv2.Close()
	c2 := NewClient(Credentials{AccessToken: "t"},
		AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL(srv2.URL), WithClock(fixedMetaClock()))
	if _, err := c2.CreateCampaign(context.Background(), input); err != nil {
		t.Fatalf("agreeing override: CreateCampaign error: %v", err)
	}
	if got := adsetCap.get()["daily_budget"]; got != float64(500000) {
		t.Errorf("daily_budget = %v, want 500000 (5000 × offset 100)", got)
	}
}

// TestCreateCampaignRejectsEmptyProjectBeforeAnyPost verifies that an empty or
// whitespace-only Project is rejected during pre-flight validation, before any
// mutating call. The campaign name's Project segment must be the caller-supplied
// canonical LFX slug; silently substituting a placeholder (e.g. "tlf") could
// mis-attribute a non-Linux-Foundation campaign to the wrong project.
func TestCreateCampaignRejectsEmptyProjectBeforeAnyPost(t *testing.T) {
	base := func() CampaignInput {
		return CampaignInput{
			EventName:       "E",
			Project:         "tlf",
			RegistrationURL: "https://x.example.org/e",
			GeoTargets:      []string{"US"},
			Budget:          10,
			StartDate:       "2026-08-01",
			EndDate:         "2026-08-31",
			Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
		}
	}
	for _, project := range []string{"", "   "} {
		srv := noPostServer(t)
		c := NewClient(Credentials{AccessToken: "t"},
			AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
			WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
		in := base()
		in.Project = project
		_, err := c.CreateCampaign(context.Background(), in)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "project is required") {
			t.Fatalf("project %q: err = %v, want it to mention Project is required", project, err)
		}
	}
}

// TestCreateCampaignRejectsEmptyEventNameBeforeAnyPost verifies that an empty or
// whitespace-only EventName is rejected during pre-flight validation, before any
// mutating call. EventName is the base-name segment of every generated name and
// feeds attribution; a blank value would otherwise create paid resources with an
// empty base-name segment (e.g. " - Traffic") and break attribution.
func TestCreateCampaignRejectsEmptyEventNameBeforeAnyPost(t *testing.T) {
	base := func() CampaignInput {
		return CampaignInput{
			EventName:       "E",
			Project:         "tlf",
			RegistrationURL: "https://x.example.org/e",
			GeoTargets:      []string{"US"},
			Budget:          10,
			StartDate:       "2026-08-01",
			EndDate:         "2026-08-31",
			Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
		}
	}
	for _, eventName := range []string{"", "   ", "\t\n"} {
		srv := noPostServer(t)
		c := NewClient(Credentials{AccessToken: "t"},
			AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
			WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
		in := base()
		in.EventName = eventName
		_, err := c.CreateCampaign(context.Background(), in)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "event name is required") {
			t.Fatalf("event name %q: err = %v, want it to mention event name is required", eventName, err)
		}
	}
}

func TestCreateCampaignSkipsRegulatedGeos(t *testing.T) {
	adsetCap := newBodyCapture()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000011"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			adsetCap.set(decodeBody(t, r))
			_, _ = io.WriteString(w, `{"id":"120200000000011"}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			_, _ = io.WriteString(w, `{"id":"cr1"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad1"}`)
		}
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US", "SG", "KR"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	adsetBody := adsetCap.get()
	geo := adsetBody["targeting"].(map[string]any)["geo_locations"].(map[string]any)["countries"].([]any)
	if len(geo) != 1 || geo[0] != "US" {
		t.Errorf("geo countries = %v, want [US]", geo)
	}
	if !anyStepContains(res.Steps, "Geo targets skipped") {
		t.Errorf("expected a skipped-geo step, got %v", res.Steps)
	}
}

// TestCreateCampaignReportsDroppedIneligibleGeos verifies that when eligible and
// ineligible/sanctioned geos are mixed (US + IR), the dropped ineligible code is
// surfaced in a step — a caller must not silently believe a sanctioned country is
// being targeted.
func TestCreateCampaignReportsDroppedIneligibleGeos(t *testing.T) {
	adsetCap := newBodyCapture()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000011"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			adsetCap.set(decodeBody(t, r))
			_, _ = io.WriteString(w, `{"id":"120200000000011"}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			_, _ = io.WriteString(w, `{"id":"cr1"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad1"}`)
		}
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US", "IR"}, // IR is sanctioned/ineligible
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	geo := adsetCap.get()["targeting"].(map[string]any)["geo_locations"].(map[string]any)["countries"].([]any)
	if len(geo) != 1 || geo[0] != "US" {
		t.Errorf("geo countries = %v, want [US] (IR dropped)", geo)
	}
	dropStep := false
	for _, s := range res.Steps {
		if strings.Contains(s, "Geo targets dropped") && strings.Contains(s, "IR") {
			dropStep = true
		}
	}
	if !dropStep {
		t.Errorf("expected a step naming the dropped ineligible geo IR, got %v", res.Steps)
	}
}

// TestCreateCampaignGeoStepsWithholdURLEntries pins that the success-path "Geo targets
// dropped"/"skipped" Steps lines render each entry through callerValueList (issue #208): the
// Steps are saved on the create job, so a URL-shaped geo entry carrying a token must read
// "(value withheld)", while the dropped valid-format codes are still named, quoted.
func TestCreateCampaignGeoStepsWithholdURLEntries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000011"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			_, _ = io.WriteString(w, `{"id":"120200000000011"}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			_, _ = io.WriteString(w, `{"id":"cr1"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad1"}`)
		}
	}))
	defer srv.Close()

	const secret = "s3cr3tT0kenValue"
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US", "https://evil.example/reset?token=" + secret, "IR", "SG"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	var dropped, skipped string
	for _, s := range res.Steps {
		low := strings.ToLower(s)
		if strings.Contains(low, "evil") || strings.Contains(low, strings.ToLower(secret)) {
			t.Errorf("step echoes the URL-shaped geo entry: %q", s)
		}
		if strings.HasPrefix(s, "Geo targets dropped") {
			dropped = s
		}
		if strings.HasPrefix(s, "Geo targets skipped") {
			skipped = s
		}
	}
	if !strings.HasSuffix(dropped, `: (value withheld), "IR"`) {
		t.Errorf("dropped step = %q, want it to withhold the URL and name \"IR\" quoted", dropped)
	}
	if !strings.HasSuffix(skipped, `: "SG"`) {
		t.Errorf("skipped step = %q, want it to name \"SG\" quoted", skipped)
	}
}

func TestCreateCampaignAllGeosRegulated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"name":"x"}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"SG", "KR"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "supply at least one eligible") {
		t.Fatalf("expected regulated-geo error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// Graph API error body -> Go error mapping
// ---------------------------------------------------------------------------

func TestGraphAPIErrorMapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"Invalid parameter","type":"OAuthException","code":100,"fbtrace_id":"XYZ"}}`)
		}
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil {
		t.Fatalf("expected an error")
	}
	apiErr, ok := err.(*APIError)
	if !ok {
		t.Fatalf("error type = %T, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", apiErr.StatusCode)
	}
	if apiErr.Message != "Invalid parameter" {
		t.Errorf("message = %q, want 'Invalid parameter'", apiErr.Message)
	}
	// The Graph envelope's diagnostic fields must be preserved so callers can
	// distinguish invalid-params vs auth failures and quote Meta's trace id.
	if apiErr.Type != "OAuthException" {
		t.Errorf("type = %q, want 'OAuthException'", apiErr.Type)
	}
	if apiErr.Code != 100 {
		t.Errorf("code = %d, want 100", apiErr.Code)
	}
	if apiErr.FBTraceID != "XYZ" {
		t.Errorf("fbtrace_id = %q, want 'XYZ'", apiErr.FBTraceID)
	}
	// ...and they must appear in the error string (fbtrace_id is critical for
	// Meta support tickets).
	msg := apiErr.Error()
	for _, want := range []string{"OAuthException", "code: 100", "fbtrace_id: XYZ"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error string %q missing %q", msg, want)
		}
	}
}

// TestNonGraphErrorBodyRedactsReflectedCredentials is the other half of
// TestNonGraphErrorBodySurfaces. That test pins that the raw body is NOT dropped; this
// one pins WHAT MUST BE DROPPED FROM IT. The two constrain each other: a fix that
// satisfies this one by discarding the snippet fails that one, and vice versa.
//
// The vector is specific to this client: it authenticates by putting access_token (and
// appsecret_proof) in the QUERY STRING, so any upstream that echoes the request line —
// a WAF block page, a proxy debug page, an API gateway 4xx — hands a LIVE credential
// straight back in the response body, which the non-Graph fallback then stores in
// APIError.Message and every log/5xx downstream inherits. safeErrSummary in
// internal/service bounds and sanitizes that text but does not redact it, so the
// redaction has to happen here, before it enters the error chain.
func TestNonGraphErrorBodyRedactsReflectedCredentials(t *testing.T) {
	const sentinel = "EAAGsentinelLIVETOKEN123"
	// Deliberately printable and free of control characters: safeErrSummary would pass
	// this through untouched, which is the point.
	body := `<html>403 blocked by proxy: GET /v21.0/act_1/campaigns?access_token=` + sentinel +
		`&appsecret_proof=` + sentinel + `abc (header "Authorization: Bearer ` + sentinel + `")</html>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"name":"x"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, body)
		}
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: sentinel}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil {
		t.Fatalf("expected an error")
	}
	if strings.Contains(err.Error(), sentinel) {
		t.Errorf("the reflected credential survived into the error chain:\n%s", err.Error())
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error type = %T, want an unwrappable *APIError", err)
	}
	if strings.Contains(apiErr.Message, sentinel) {
		t.Errorf("APIError.Message = %q, want the credential values redacted", apiErr.Message)
	}
	// The diagnostic value has to survive, or the redaction is just deletion: the
	// operator still needs to see that a proxy blocked the call and that the body
	// echoed a token.
	for _, want := range []string{"403 blocked by proxy", "access_token", "[REDACTED]"} {
		if !strings.Contains(apiErr.Message, want) {
			t.Errorf("APIError.Message = %q, want it to still contain %q", apiErr.Message, want)
		}
	}
}

// TestNonGraphErrorBodySurfaces verifies that a non-2xx response whose body is
// NOT a Graph error envelope still surfaces the raw body in the error, rather
// than pointing at nonexistent server logs. A 5xx on the campaign create is
// AMBIGUOUS, so CreateCampaign wraps the *APIError in an UNCONFIRMED partial
// result; the underlying *APIError (and its raw body snippet) must still be
// reachable via errors.As.
func TestNonGraphErrorBodySurfaces(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"name":"x"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "<html>502 Bad Gateway from upstream proxy</html>")
		}
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil {
		t.Fatalf("expected an error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error type = %T, want an unwrappable *APIError", err)
	}
	if !strings.Contains(apiErr.Message, "502 Bad Gateway from upstream proxy") {
		t.Errorf("APIError.Message = %q, want the raw body snippet", apiErr.Message)
	}
	if !strings.Contains(err.Error(), "502 Bad Gateway from upstream proxy") {
		t.Errorf("error string = %q, want the raw body snippet", err.Error())
	}
	if strings.Contains(err.Error(), "server logs") {
		t.Errorf("error string %q must not reference server logs", err.Error())
	}
}

// ---------------------------------------------------------------------------
// Non-fatal failure paths (per-variant ad failure; account verification)
// ---------------------------------------------------------------------------

// TestCreateCampaignPerVariantFailureIsNonFatal verifies that when the FIRST
// variant's creative call fails, the campaign still succeeds, a later variant is
// still created, AdCount counts only the successes, and the failure is recorded
// as a step.
func TestCreateCampaignPerVariantFailureIsNonFatal(t *testing.T) {
	var creativeCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			_, _ = io.WriteString(w, `{"id":"120200000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			// Fail the first creative; succeed on all subsequent ones.
			if atomic.AddInt32(&creativeCalls, 1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"bad creative","code":100}}`)
				return
			}
			_, _ = io.WriteString(w, `{"id":"creative_ok"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad_ok"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants: []AdVariant{
			{PrimaryText: "p1", Headline: "h1"},
			{PrimaryText: "p2", Headline: "h2"},
		},
	})
	if err != nil {
		t.Fatalf("CreateCampaign should not fail when one variant fails: %v", err)
	}
	if res.CampaignID != "120100000000001" {
		t.Errorf("campaign id = %q, want camp_1", res.CampaignID)
	}
	if res.AdCount != 1 {
		t.Errorf("ad count = %d, want 1 (only the second variant succeeds)", res.AdCount)
	}
	if !anyStepContains(res.Steps, "Ad 1 failed") {
		t.Errorf("expected an 'Ad 1 failed' step, got %v", res.Steps)
	}
	if !anyStepContains(res.Steps, "Ad 2 created") {
		t.Errorf("expected an 'Ad 2 created' step, got %v", res.Steps)
	}
}

// TestCreateCampaignContextCancelDuringNameLookupRetainsPartial pins that a caller context
// cancelled DURING the by-name campaign lookup is reported as UNCONFIRMED with the
// name-carrying partial retained, not as a clean "nothing created" failure.
//
// The lookup's whole purpose is to find a campaign a PRIOR ambiguous attempt may already
// have created under the same deterministic name. A cancel leaves that unanswered, so it is
// ambiguous in exactly the way a transport failure is. Returning a bare (nil, err) would make
// IsOutcomeUnconfirmed false, the dispatcher would record a clean failure and release the
// claim, and the retry would POST the same name again — and Meta enforces no name
// uniqueness, so that is a duplicate PAID campaign, the defect this lookup exists to prevent.
func TestCreateCampaignContextCancelDuringNameLookupRetainsPartial(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && strings.Contains(req.URL.RawQuery, "filtering") {
			cancel()
			return nil, fmt.Errorf("Get %q: %w", req.URL.String(), context.Canceled)
		}
		if req.Method == http.MethodPost {
			t.Errorf("no mutating call may be made after the lookup was cut short: %s %s", req.Method, req.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"name":"x"}`)),
			Request:    req,
		}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(ctx, CampaignInput{
		EventName: "E", Project: "tlf", Objective: "traffic",
		RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
		Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
		ReconcileByName: true,
	})
	if err == nil {
		t.Fatal("expected an error when the caller context is cancelled during the name lookup")
	}
	if res == nil || res.CampaignName == "" {
		t.Fatalf("expected a partial result carrying the campaign name so a retry can reconcile, got %+v", res)
	}
	if !IsOutcomeUnconfirmed(err) {
		t.Errorf("error must classify as UNCONFIRMED so the dispatcher keeps the claim, got %v", err)
	}
	if !anyStepContains(res.Steps, "UNCONFIRMED") && !anyStepContains(res.Steps, "CUT SHORT") {
		t.Errorf("expected a step recording the unconfirmed lookup, got %v", res.Steps)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("the cancellation cause must stay reachable, got %v", err)
	}
}

// TestCreateCampaignContextCancelDuringAdsIsFatal verifies that a cancelled
// CALLER context observed while creating a variant ad is FATAL: CreateCampaign
// must return an error rather than reporting a "successful" result after its
// context died. The decision keys off the caller ctx (ctx.Err()), not errors.Is
// on the returned error, so this test cancels the CALLER ctx directly.
func TestCreateCampaignContextCancelDuringAdsIsFatal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	// A RoundTripper that succeeds for the account GET, campaign, and ad-set calls
	// but, on the first /adcreatives call, cancels the caller ctx and returns the
	// context.Canceled error that c.httpClient.Do surfaces mid-flight. Deterministic
	// and non-blocking (no server goroutine to drain).
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/adcreatives") {
			cancel()
			return nil, fmt.Errorf("Post %q: %w", req.URL.String(), context.Canceled)
		}
		body := `{"id":"120100000000012"}`
		switch {
		case req.Method == http.MethodGet && strings.Contains(req.URL.RawQuery, "filtering"):
			body = `{"data":[]}`
		case req.Method == http.MethodGet:
			body = `{"name":"x"}`
		case strings.HasSuffix(req.URL.Path, "/campaigns"):
			body = `{"id":"120100000000001"}`
		case strings.HasSuffix(req.URL.Path, "/adsets"):
			body = `{"id":"120200000000001"}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	defer cancel()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(ctx, CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil {
		t.Fatalf("expected error after context cancellation, got success: %+v", res)
	}
	// A caller-cancel during ad creation is still fatal (error returned), but the
	// campaign + ad set already exist, so a partial result must carry their IDs for
	// cleanup/reconcile rather than being discarded.
	if res == nil {
		t.Fatal("expected a non-nil partial result carrying the created campaign/ad set IDs, got nil")
	}
	if res.CampaignID != "120100000000001" {
		t.Errorf("partial result CampaignID = %q, want camp_1", res.CampaignID)
	}
	if res.AdSetID != "120200000000001" {
		t.Errorf("partial result AdSetID = %q, want adset_1", res.AdSetID)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want it to wrap context.Canceled", err)
	}
}

// TestCreateCampaignContextCancelAfterCreativeSurfacesOrphan verifies that when
// the caller ctx is cancelled DURING the /ads call — after the adcreative was
// already created — the fatal error names the orphaned creative id, so the
// known paid-adjacent resource isn't silently lost (the non-fatal path already
// reports it; the fatal ctx-cancel path must too).
func TestCreateCampaignContextCancelAfterCreativeSurfacesOrphan(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	// Succeed through the adcreative (returning a real id), then cancel the caller
	// ctx and fail the /ads call — mirroring http.Client.Do surfacing the cancel.
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/ads") {
			cancel()
			return nil, fmt.Errorf("Post %q: %w", req.URL.String(), context.Canceled)
		}
		body := `{"id":"120100000000012"}`
		switch {
		case req.Method == http.MethodGet && strings.Contains(req.URL.RawQuery, "filtering"):
			body = `{"data":[]}`
		case req.Method == http.MethodGet:
			body = `{"name":"x"}`
		case strings.HasSuffix(req.URL.Path, "/campaigns"):
			body = `{"id":"120100000000001"}`
		case strings.HasSuffix(req.URL.Path, "/adsets"):
			body = `{"id":"120200000000001"}`
		case strings.HasSuffix(req.URL.Path, "/adcreatives"):
			body = `{"id":"creative_orphan_9"}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	defer cancel()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(ctx, CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil {
		t.Fatalf("expected error after context cancellation, got success: %+v", res)
	}
	// Fatal (error returned), but campaign + ad set already exist, so a partial
	// result must carry their IDs. The orphaned creative id has no CampaignResult
	// field, so it stays surfaced in the error string (asserted below).
	if res == nil {
		t.Fatal("expected a non-nil partial result carrying the created campaign/ad set IDs, got nil")
	}
	if res.CampaignID != "120100000000001" {
		t.Errorf("partial result CampaignID = %q, want camp_1", res.CampaignID)
	}
	if res.AdSetID != "120200000000001" {
		t.Errorf("partial result AdSetID = %q, want adset_1", res.AdSetID)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want it to wrap context.Canceled", err)
	}
	if !strings.Contains(err.Error(), "creative_orphan_9") {
		t.Errorf("err = %v, want it to name the orphaned creative id creative_orphan_9", err)
	}
}

// TestCreateCampaignPerCreativeTimeoutIsNonFatal verifies that a per-creative
// request failing with a DeadlineExceeded-like error while the CALLER context is
// still live stays NON-fatal: the campaign still returns and the failure is
// recorded as a warning step. This is the client's own http.Client.Timeout case —
// it must NOT abort the whole campaign (contrast with the caller-cancel test).
// The timeout is an AMBIGUOUS outcome (the creative MAY have been created), so
// the step is worded UNCONFIRMED rather than a definite "failed / create
// manually" that could duplicate the creative.
func TestCreateCampaignPerCreativeTimeoutIsNonFatal(t *testing.T) {
	// The caller ctx is never cancelled. The first /adcreatives call fails with a
	// url error wrapping context.DeadlineExceeded — exactly what http.Client.Timeout
	// surfaces — but ctx.Err() stays nil, so it must be treated as an ordinary
	// per-creative failure.
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/adcreatives") {
			return nil, &url.Error{
				Op:  "Post",
				URL: req.URL.String(),
				Err: fmt.Errorf("net/http: request canceled (Client.Timeout exceeded while awaiting headers): %w", context.DeadlineExceeded),
			}
		}
		body := `{"id":"120100000000012"}`
		switch {
		case req.Method == http.MethodGet && strings.Contains(req.URL.RawQuery, "filtering"):
			body = `{"data":[]}`
		case req.Method == http.MethodGet:
			body = `{"name":"x"}`
		case strings.HasSuffix(req.URL.Path, "/campaigns"):
			body = `{"id":"120100000000001"}`
		case strings.HasSuffix(req.URL.Path, "/adsets"):
			body = `{"id":"120200000000001"}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err != nil {
		t.Fatalf("per-creative timeout with a live caller ctx must be non-fatal: %v", err)
	}
	if res == nil {
		t.Fatalf("expected a campaign result, got nil")
	}
	if res.CampaignID != "120100000000001" {
		t.Errorf("campaign id = %q, want camp_1", res.CampaignID)
	}
	// The creative failed, so no ad was created, but the campaign still returns.
	if res.AdCount != 0 {
		t.Errorf("ad count = %d, want 0 (the only creative timed out)", res.AdCount)
	}
	if !anyStepContains(res.Steps, "Ad/creative creation outcome UNCONFIRMED for variant 1") {
		t.Errorf("expected an UNCONFIRMED warning step for the timed-out creative, got %v", res.Steps)
	}
}

// TestCreateCampaignAccountVerificationFailureIsNonFatal verifies that a failing
// account-verification GET does not abort creation: the campaign is still created
// and a warning step is recorded.
func TestCreateCampaignAccountVerificationFailureIsNonFatal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			// Account verification fails.
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"account lookup failed"}}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			_, _ = io.WriteString(w, `{"id":"120200000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			_, _ = io.WriteString(w, `{"id":"creative_1"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad_1"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", Label: "LF Core", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err != nil {
		t.Fatalf("account verification failure must be non-fatal: %v", err)
	}
	if res.CampaignID != "120100000000001" {
		t.Errorf("campaign id = %q, want camp_1", res.CampaignID)
	}
	if res.AdCount != 1 {
		t.Errorf("ad count = %d, want 1", res.AdCount)
	}
	if !anyStepContains(res.Steps, "Account preflight warning") {
		t.Errorf("expected an 'Account preflight warning' step, got %v", res.Steps)
	}
}

// TestCreateCampaignNormalizesObjective verifies that a padded / mixed-case
// Objective is trimmed and lowercased so it resolves like the canonical value
// instead of failing the objectiveParams lookup as "unknown", and that a
// whitespace-only Objective defaults to traffic.
func TestCreateCampaignNormalizesObjective(t *testing.T) {
	cases := []struct {
		name         string
		objective    string
		wantCampaign string
		wantOptGoal  string
	}{
		{"padded lowercase", "  traffic  ", "OUTCOME_TRAFFIC", "LINK_CLICKS"},
		{"mixed case", "AwArEnEsS", "OUTCOME_AWARENESS", "REACH"},
		{"whitespace only defaults to traffic", "   ", "OUTCOME_TRAFFIC", "LINK_CLICKS"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			campaignCap := newBodyCapture()
			adsetCap := newBodyCapture()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
					// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
					_, _ = io.WriteString(w, `{"data":[]}`)
				case r.Method == http.MethodGet:
					_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
				case strings.HasSuffix(r.URL.Path, "/campaigns"):
					campaignCap.set(decodeBody(t, r))
					_, _ = io.WriteString(w, `{"id":"120100000000001"}`)
				case strings.HasSuffix(r.URL.Path, "/adsets"):
					adsetCap.set(decodeBody(t, r))
					_, _ = io.WriteString(w, `{"id":"120200000000001"}`)
				case strings.HasSuffix(r.URL.Path, "/adcreatives"):
					_, _ = io.WriteString(w, `{"id":"creative_1"}`)
				case strings.HasSuffix(r.URL.Path, "/ads"):
					_, _ = io.WriteString(w, `{"id":"ad_1"}`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
				WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
			_, err := c.CreateCampaign(context.Background(), CampaignInput{
				EventName: "E", Project: "tlf", Objective: tc.objective,
				RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
				Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
				Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
			})
			if err != nil {
				t.Fatalf("objective %q should normalize and succeed, got err = %v", tc.objective, err)
			}
			if got := campaignCap.get()["objective"]; got != tc.wantCampaign {
				t.Errorf("campaign objective = %v, want %v", got, tc.wantCampaign)
			}
			if got := adsetCap.get()["optimization_goal"]; got != tc.wantOptGoal {
				t.Errorf("optimization_goal = %v, want %v", got, tc.wantOptGoal)
			}
		})
	}
}

// TestCreateCampaignRejectsInactiveAccountBeforeAnyPost verifies that a successful
// preflight reporting a known-inactive account_status (e.g. 2 = disabled) fails
// BEFORE any mutating call, rather than creating a paid campaign that Meta would
// reject at a later step. account_status is fetched during the preflight, so a
// successful GET alone must not be treated as "verified/active".
func TestCreateCampaignRejectsInactiveAccountBeforeAnyPost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			t.Errorf("unexpected POST to %s: an inactive account must fail before mutation", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"name":"x","account_status":2,"currency":"USD"}`)
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", RegistrationURL: "https://x.example.org/e",
		GeoTargets: []string{"US"}, Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "not active") {
		t.Fatalf("err = %v, want inactive-account rejection before mutation", err)
	}
}

// TestCreateCampaignAcceptsAnyActiveAccountStatus verifies account_status 201
// (ANY_ACTIVE — a Meta aggregate, not a per-account inactive state) is NOT
// treated as inactive, so the campaign proceeds.
func TestCreateCampaignAcceptsAnyActiveAccountStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x","account_status":201,"currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000011"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			_, _ = io.WriteString(w, `{"id":"120200000000011"}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			_, _ = io.WriteString(w, `{"id":"cr1"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad1"}`)
		}
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	if _, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", RegistrationURL: "https://x.example.org/e",
		GeoTargets: []string{"US"}, Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	}); err != nil {
		t.Errorf("account_status 201 (ANY_ACTIVE) must be accepted, got error: %v", err)
	}
}

// TestCreateCampaignRejectsOverlongCreativeNameBeforeAnyPost verifies an
// EventName long enough to push the composed creative name ("<EventName> -
// Variant N") past Meta's 255-char cap is rejected before any POST — it must not
// create the campaign + ad set and then fail at every creative.
func TestCreateCampaignRejectsOverlongCreativeNameBeforeAnyPost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			t.Errorf("no POST should happen for an over-long creative name: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: strings.Repeat("E", 260), Project: "tlf", RegistrationURL: "https://x.example.org/e",
		GeoTargets: []string{"US"}, Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "ad-creative name") {
		t.Fatalf("err = %v, want ad-creative-name length rejection before mutation", err)
	}
}

// TestValidateRegistrationURLRejectsMalformedQuery verifies a registration URL
// whose query can't be cleanly parsed (so u.Query() would silently drop a param)
// is rejected up front.
func TestValidateRegistrationURLRejectsMalformedQuery(t *testing.T) {
	if err := validateRegistrationURL("https://x.example.org/e?a=%zz"); err == nil {
		t.Error("malformed-query registration URL should be rejected")
	}
	if err := validateRegistrationURL("https://x.example.org/e?a=b&c=d"); err != nil {
		t.Errorf("well-formed query should pass, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// Input validation errors
// ---------------------------------------------------------------------------

func TestCreateCampaignValidation(t *testing.T) {
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL("http://unused.invalid"), WithClock(fixedMetaClock()))
	base := CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	}

	tests := []struct {
		name   string
		mutate func(*CampaignInput)
		want   string
	}{
		{"no variants", func(in *CampaignInput) { in.Variants = nil }, "at least one ad variant"},
		{"empty variants", func(in *CampaignInput) { in.Variants = []AdVariant{{PrimaryText: " ", Headline: ""}} }, "non-empty primary text"},
		{"bad url", func(in *CampaignInput) { in.RegistrationURL = "http://x.example" }, "must use HTTPS"},
		{"bad budget", func(in *CampaignInput) { in.Budget = 0 }, "positive number"},
		{"sub-cent budget rounds to zero", func(in *CampaignInput) { in.Budget = 0.001 }, "budget too small"},
		{"bad start date", func(in *CampaignInput) { in.StartDate = "2026/08/01" }, "invalid start date"},
		{"impossible calendar date", func(in *CampaignInput) { in.StartDate = "2026-13-40" }, "invalid start date"},
		{"end before start", func(in *CampaignInput) { in.EndDate = "2026-07-01" }, "must be after start date"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := base
			tc.mutate(&in)
			_, err := c.CreateCampaign(context.Background(), in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

// noPostServer returns an httptest server that fails the test if it ever
// receives a POST (a mutating call). GETs return a benign body so account
// verification succeeds.
func noPostServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			t.Errorf("unexpected POST (mutating call) to %s: input validation should have failed first", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"name":"x"}`)
	}))
}

func TestCreateCampaignRejectsSubCentBudgetBeforeAnyPost(t *testing.T) {
	srv := noPostServer(t)
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          0.001,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "budget too small") {
		t.Fatalf("err = %v, want 'budget too small'", err)
	}
}

// TestCreateCampaignRejectsOverLimitCopyBeforeAnyPost verifies that a variant
// whose copy exceeds Meta's per-field character limits is rejected during
// pre-flight validation, before any mutating call — so over-limit copy fails
// fast rather than after a paid campaign/ad-set already exists (the creative
// call is non-fatal and would otherwise leave an orphaned paid campaign).
func TestCreateCampaignRejectsOverLimitCopyBeforeAnyPost(t *testing.T) {
	base := func() CampaignInput {
		return CampaignInput{
			EventName:       "E",
			Project:         "tlf",
			RegistrationURL: "https://x.example.org/e",
			GeoTargets:      []string{"US"},
			Budget:          10,
			StartDate:       "2026-08-01",
			EndDate:         "2026-08-31",
			Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
		}
	}
	cases := []struct {
		name    string
		mutate  func(in *CampaignInput)
		wantSub string
	}{
		{"over-limit primary text", func(in *CampaignInput) {
			in.Variants[0].PrimaryText = strings.Repeat("a", maxPrimaryTextChars+1)
		}, "primary text"},
		{"over-limit headline", func(in *CampaignInput) {
			in.Variants[0].Headline = strings.Repeat("h", maxHeadlineChars+1)
		}, "headline"},
		{"over-limit description", func(in *CampaignInput) {
			in.Variants[0].Description = strings.Repeat("d", maxDescriptionChars+1)
		}, "description"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := noPostServer(t)
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
			in := base()
			tc.mutate(&in)
			_, err := c.CreateCampaign(context.Background(), in)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.wantSub)
			}
		})
	}
}

// TestCreateCampaignAtLimitCopyAllowed verifies that copy exactly at the limit
// (and multi-byte runes counted by rune, not byte) passes validation.
func TestCreateCampaignAtLimitCopyAllowed(t *testing.T) {
	// posts is written by the httptest handler goroutine and read by the test
	// goroutine below, so it must be accessed atomically to stay race-free under
	// `go test -race`.
	var posts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			atomic.AddInt32(&posts, 1)
			_, _ = io.WriteString(w, `{"id":"120100000000012"}`)
			return
		}
		if strings.Contains(r.URL.RawQuery, "filtering") {
			_, _ = io.WriteString(w, `{"data":[]}`)
			return
		}
		_, _ = io.WriteString(w, `{"name":"x"}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	// Use multi-byte runes to prove the check counts runes, not bytes: a headline
	// of maxHeadlineChars 'é' runes is 2*maxHeadlineChars bytes but still valid.
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants: []AdVariant{{
			PrimaryText: strings.Repeat("a", maxPrimaryTextChars),
			Headline:    strings.Repeat("é", maxHeadlineChars),
			Description: strings.Repeat("d", maxDescriptionChars),
		}},
	})
	if err != nil {
		t.Fatalf("at-limit copy should be accepted, got err = %v", err)
	}
	if atomic.LoadInt32(&posts) == 0 {
		t.Errorf("expected mutating calls to proceed for at-limit copy")
	}
}

func TestCreateCampaignAllDisabledPlacementsMakesZeroPosts(t *testing.T) {
	srv := noPostServer(t)
	defer srv.Close()
	f := false
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Placements:      Placement{FacebookFeed: &f, InstagramFeed: &f},
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "at least one placement") {
		t.Fatalf("err = %v, want 'at least one placement'", err)
	}
}

func TestCreateCampaignRequiresPageIDBeforeAnyPost(t *testing.T) {
	srv := noPostServer(t)
	defer srv.Close()
	// PageID intentionally left empty.
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "PageID is required") {
		t.Fatalf("err = %v, want 'PageID is required'", err)
	}
}

func TestCreateCampaignRequiresAccountIDBeforeAnyPost(t *testing.T) {
	srv := noPostServer(t)
	defer srv.Close()
	// AccountID intentionally left empty; an empty ID would build "//campaigns".
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "AccountID is required") {
		t.Fatalf("err = %v, want 'AccountID is required'", err)
	}
}

func TestCreateCampaignImpossibleDateMakesZeroPosts(t *testing.T) {
	srv := noPostServer(t)
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-13-40",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "invalid start date") {
		t.Fatalf("err = %v, want 'invalid start date'", err)
	}
}

// TestCreateCampaignRejectsPortOnlyURLBeforeAnyPost verifies a port-only /
// empty-hostname destination URL is rejected at preflight, before any mutating
// call — so no campaign or ad set is created for an unreachable destination.
func TestCreateCampaignRejectsPortOnlyURLBeforeAnyPost(t *testing.T) {
	srv := noPostServer(t)
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://:443",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "not a valid URL") {
		t.Fatalf("err = %v, want 'not a valid URL'", err)
	}
}

// TestCreateCampaignAdSetFailureReportsOrphanCampaignID verifies that when the
// ad-set call fails AFTER the campaign was created, the returned error carries
// the created (PAUSED) campaign id so the caller can identify the orphan.
func TestCreateCampaignAdSetFailureReportsOrphanCampaignID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000777"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"bad ad set"}}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil {
		t.Fatalf("expected an error when the ad set fails")
	}
	if !strings.Contains(err.Error(), "120100000000777") {
		t.Errorf("error = %q, want it to mention the orphaned campaign id camp_orphan", err.Error())
	}
	if !strings.Contains(err.Error(), "PAUSED") {
		t.Errorf("error = %q, want it to note the campaign is PAUSED", err.Error())
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// decodeBody decodes a JSON request body inside an httptest handler goroutine.
// It uses t.Errorf (not t.Fatalf): FailNow/Fatalf must only be called from the
// test goroutine, so a malformed payload records a failure and returns an empty
// map rather than trying to abort from the wrong goroutine.
func decodeBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		t.Errorf("decode body: %v", err)
		return map[string]any{}
	}
	return m
}

// bodyCapture provides a race-free handoff of a request body decoded inside an
// httptest handler goroutine to the test goroutine. The handler calls set(); the
// test calls get() after CreateCampaign returns. The buffered channel creates the
// happens-before edge that -race requires (the send in the handler happens-before
// the receive in the test), and buffering keeps the handler from blocking if the
// body is captured more than once.
type bodyCapture struct {
	ch chan map[string]any
}

func newBodyCapture() *bodyCapture {
	// Buffer generously so a handler never blocks even if the endpoint is hit
	// more than once; get() drains to the most recent value.
	return &bodyCapture{ch: make(chan map[string]any, 16)}
}

func (b *bodyCapture) set(m map[string]any) { b.ch <- m }

// get returns the most recently captured body, or nil if nothing was captured.
// It must be called from the test goroutine after the request(s) have completed.
func (b *bodyCapture) get() map[string]any {
	var last map[string]any
	for {
		select {
		case m := <-b.ch:
			last = m
		default:
			return last
		}
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func anyStepContains(steps []string, sub string) bool {
	for _, s := range steps {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 429 rate-limit retry/backoff
// ---------------------------------------------------------------------------

// TestDoRequestRetriesOn429 verifies that a 429 followed by a 200 is retried and
// ultimately succeeds. A short Retry-After keeps the test fast.
func TestDoRequestRetriesOn429(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Retry-After", "0") // 0 -> falls back to base backoff
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"123"}`)
	}))
	defer srv.Close()

	// Shrink the base backoff so the fallback wait doesn't slow the test.
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"},
		WithBaseURL(srv.URL), withRetryBaseDelay(time.Millisecond))
	var out createResponse
	if err := c.doRequest(context.Background(), http.MethodPost, "/x", map[string]any{"k": "v"}, &out); err != nil {
		t.Fatalf("doRequest: %v", err)
	}
	if out.ID != "123" {
		t.Errorf("id = %q, want 123", out.ID)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("server calls = %d, want 2 (one 429 + one success)", got)
	}
}

// TestDoRequestAbortsOnOverCapRetryAfter verifies that a server-declared
// Retry-After exceeding maxRetryWait ABORTS immediately (does not clamp and retry
// early while Meta is still throttling), issuing exactly one request.
func TestDoRequestAbortsOnOverCapRetryAfter(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Retry-After", "600") // 10 min, well over maxRetryWait
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"},
		WithBaseURL(srv.URL), withRetryBaseDelay(time.Millisecond))
	var out createResponse
	err := c.doRequest(context.Background(), http.MethodPost, "/x", map[string]any{"k": "v"}, &out)
	if err == nil {
		t.Fatal("expected a rate-limit abort error on an over-cap Retry-After")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("server calls = %d, want 1 (abort, not clamp+retry)", got)
	}
}

// TestDoRequestExhaustsRetries verifies that persistent 429s return an error
// after retryMax attempts rather than looping forever.
func TestDoRequestExhaustsRetries(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"},
		WithBaseURL(srv.URL), withRetryBaseDelay(time.Millisecond))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := c.doRequest(ctx, http.MethodGet, "/x", nil, nil)
	if err == nil {
		t.Fatalf("expected an error after exhausting retries")
	}
	apiErr, ok := err.(*APIError)
	if !ok {
		t.Fatalf("error type = %T, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429", apiErr.StatusCode)
	}
	// 1 initial + retryMax retries = retryMax+1 total server hits.
	if got := atomic.LoadInt32(&calls); got != int32(retryMax+1) {
		t.Errorf("server calls = %d, want %d", got, retryMax+1)
	}
}

// TestParseRetryAfter covers the header parsing paths: delay-seconds, HTTP-date,
// and absent/invalid headers.
func TestParseRetryAfter(t *testing.T) {
	fixed := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "a"},
		WithClock(func() time.Time { return fixed }))

	tests := []struct {
		name   string
		header string
		want   time.Duration
	}{
		{"delay seconds", "5", 5 * time.Second},
		{"zero -> none", "0", 0},
		{"negative -> none", "-3", 0},
		{"http-date future", fixed.Add(10 * time.Second).UTC().Format(http.TimeFormat), 10 * time.Second},
		{"http-date past -> none", fixed.Add(-10 * time.Second).UTC().Format(http.TimeFormat), 0},
		{"absent -> none", "", 0},
		{"garbage -> none", "soon", 0},
		// A huge delay-seconds value must be CLAMPED to just over maxRetryWait, not
		// multiplied (which overflows time.Duration NEGATIVE and would make the
		// caller retry far too early). 10_000_000_000s is well past the ~9.2e9-second
		// wrap threshold.
		{"huge delay clamps just over max", "10000000000", maxRetryWait + time.Second},
		// Exactly at the ceiling is allowed through as-is (not spuriously clamped).
		{"delay exactly at max wait", strconv.FormatInt(int64(maxRetryWait/time.Second), 10), maxRetryWait},
		// A far-future HTTP-date is clamped the same way rather than returning an
		// enormous positive duration.
		{"far-future http-date clamps just over max", fixed.Add(365 * 24 * time.Hour).UTC().Format(http.TimeFormat), maxRetryWait + time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{Header: http.Header{}}
			if tt.header != "" {
				resp.Header.Set("Retry-After", tt.header)
			}
			if got := c.parseRetryAfter(resp); got != tt.want {
				t.Errorf("parseRetryAfter(%q) = %v, want %v", tt.header, got, tt.want)
			}
		})
	}
}

// TestDoRequestRetryHonorsContextCancel verifies that a cancelled context during
// 429 backoff aborts promptly rather than sleeping out the full delay.
func TestDoRequestRetryHonorsContextCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30") // long enough that cancel must win
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "a"}, WithBaseURL(srv.URL))
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err := c.doRequest(ctx, http.MethodGet, "/x", nil, nil)
	if err == nil {
		t.Fatalf("expected a context error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("doRequest blocked %v; should have aborted on cancel", elapsed)
	}
}

// TestCreateCampaignSupportsLeadsObjective verifies the leads objective creates an
// interim website-traffic campaign: OUTCOME_TRAFFIC optimizing for LINK_CLICKS to
// the registration URL, with no promoted object and no pixel/lead form required.
func TestCreateCampaignSupportsLeadsObjective(t *testing.T) {
	campaignCap := newBodyCapture()
	adsetCap := newBodyCapture()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			campaignCap.set(decodeBody(t, r))
			_, _ = io.WriteString(w, `{"id":"120100000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			adsetCap.set(decodeBody(t, r))
			_, _ = io.WriteString(w, `{"id":"120200000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			_, _ = io.WriteString(w, `{"id":"creative_1"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad_1"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		Objective:       "leads",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err != nil {
		t.Fatalf("leads objective must be supported: %v", err)
	}
	if res.AdCount != 1 {
		t.Errorf("ad count = %d, want 1", res.AdCount)
	}
	campaignBody := campaignCap.get()
	adsetBody := adsetCap.get()
	if campaignBody["objective"] != "OUTCOME_TRAFFIC" {
		t.Errorf("campaign objective = %v, want OUTCOME_TRAFFIC", campaignBody["objective"])
	}
	if adsetBody["optimization_goal"] != "LINK_CLICKS" {
		t.Errorf("optimization_goal = %v, want LINK_CLICKS", adsetBody["optimization_goal"])
	}
	// Website-leads needs no promoted object (no lead form / no pixel).
	if _, ok := adsetBody["promoted_object"]; ok {
		t.Errorf("leads ad set unexpectedly carried a promoted_object: %v", adsetBody["promoted_object"])
	}
}

// TestValidateGeoTargetsExcludesNonTargetableTerritories verifies that ISO codes
// for uninhabited / non-targetable territories (AQ/BV/HM/TF/GS/UM) are dropped even
// though they are assigned ISO 3166-1 codes — they are not Meta ad-geolocation
// countries, so admitting them would create a campaign that then fails at the
// ad-set step.
func TestValidateGeoTargetsExcludesNonTargetableTerritories(t *testing.T) {
	got := validateGeoTargets([]string{"US", "AQ", "BV", "HM", "TF", "GS", "UM", "DE"})
	for _, bad := range []string{"AQ", "BV", "HM", "TF", "GS", "UM"} {
		if contains(got, bad) {
			t.Errorf("non-targetable territory %s leaked into %v", bad, got)
		}
	}
	if !contains(got, "US") || !contains(got, "DE") {
		t.Errorf("valid countries dropped: %v", got)
	}
}

// TestValidateGeoTargetsRejectsBogusISO verifies that a well-shaped but
// non-existent code (XX) is dropped and does not reach Meta.
func TestValidateGeoTargetsRejectsBogusISO(t *testing.T) {
	got := validateGeoTargets([]string{"XX", "ZZ"})
	// All inputs invalid -> defaults to US, and the bogus codes are absent.
	if len(got) != 1 || got[0] != "US" {
		t.Errorf("validateGeoTargets(XX,ZZ) = %v, want [US] (bogus codes dropped)", got)
	}
	if contains(got, "XX") || contains(got, "ZZ") {
		t.Errorf("bogus codes leaked into %v", got)
	}
	// A mix keeps the real one, drops the bogus one.
	got2 := validateGeoTargets([]string{"DE", "XX"})
	if len(got2) != 1 || got2[0] != "DE" {
		t.Errorf("validateGeoTargets(DE,XX) = %v, want [DE]", got2)
	}
}

// TestDoRequestRetriesOnGraphThrottleCode verifies a 400 with a Graph rate-limit
// envelope code is retried like a 429 and ultimately succeeds — covering both a
// classic app-level code (4) and the Marketing API account/business-use-case
// throttling code (80004), which Meta also reports over HTTP 400.
func TestDoRequestRetriesOnGraphThrottleCode(t *testing.T) {
	for _, code := range []int{4, 80004} {
		t.Run(fmt.Sprintf("code %d", code), func(t *testing.T) {
			var calls int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if atomic.AddInt32(&calls, 1) == 1 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, fmt.Sprintf(`{"error":{"message":"rate limited","code":%d}}`, code))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"123"}`)
			}))
			defer srv.Close()

			c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"},
				WithBaseURL(srv.URL), withRetryBaseDelay(time.Millisecond))
			var out createResponse
			if err := c.doRequest(context.Background(), http.MethodPost, "/x", map[string]any{"k": "v"}, &out); err != nil {
				t.Fatalf("doRequest: %v", err)
			}
			if out.ID != "123" {
				t.Errorf("id = %q, want 123", out.ID)
			}
			if got := atomic.LoadInt32(&calls); got != 2 {
				t.Errorf("server calls = %d, want 2 (one throttled 400 + one success)", got)
			}
		})
	}
}

// TestDoCreateDoesNotRepeatAThrottledCreate is the counterpart to
// TestDoRequestRetriesOnGraphThrottleCode above. The retry that is correct for a read
// is a duplicate-node bug for a create: this client's premise is that a throttle may
// arrive AFTER Meta committed the node (which is why createOutcomeAmbiguous treats one
// as UNCONFIRMED), so re-POSTing would produce two nodes with the same name inside a
// single call — and the find-by-name reconciliation runs at the start of the flow, not
// between retry attempts, so nothing would ever notice.
//
// Both throttle shapes are covered, because both are what createOutcomeAmbiguous
// classifies as ambiguous: the HTTP 429, and the HTTP 400 carrying a Graph rate-limit
// code (the form Meta actually uses most on the Marketing API).
func TestDoCreateDoesNotRepeatAThrottledCreate(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"http 429", http.StatusTooManyRequests, `{"error":{"message":"rate limited","code":4}}`},
		{"http 400 with rate-limit code", http.StatusBadRequest, `{"error":{"message":"rate limited","code":80004}}`},
		{"http 400 with app-level code", http.StatusBadRequest, `{"error":{"message":"rate limited","code":341}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				atomic.AddInt32(&calls, 1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"},
				WithBaseURL(srv.URL), withRetryBaseDelay(time.Millisecond))
			var out createResponse
			err := c.doCreate(context.Background(), "/act_1/campaigns", map[string]any{"name": "X"}, &out)
			if err == nil {
				t.Fatal("doCreate returned nil, want the rate-limit error surfaced to the caller")
			}
			// Exactly one POST: the create was sent once and never repeated.
			if got := atomic.LoadInt32(&calls); got != 1 {
				t.Errorf("server calls = %d, want 1 — a throttled create must not be re-POSTed", got)
			}
			// And the error the caller gets must still classify as UNCONFIRMED, so the
			// flow records "may exist" and an operator is sent to Ads Manager to check
			// for the node Meta may have committed. (The find-by-name reconciliation is
			// gated on ReconcileByName, which no caller sets, so it does NOT adopt the
			// node automatically.) Suppressing the retry without preserving this would
			// trade a duplicate for a silent orphan.
			if !createOutcomeAmbiguous(err) {
				t.Errorf("createOutcomeAmbiguous(%v) = false, want true", err)
			}
		})
	}
}

// TestDoRequestStillRetriesIdempotentPostThrottle pins the negative half: the
// suppression is scoped to creates, not to POST as a method. A status update asserts a
// desired state rather than creating a node, so repeating it changes nothing and the
// retry is pure availability.
func TestDoRequestStillRetriesIdempotentPostThrottle(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited","code":4}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"},
		WithBaseURL(srv.URL), withRetryBaseDelay(time.Millisecond))
	if err := c.doRequest(context.Background(), http.MethodPost, "/123", map[string]any{"status": "PAUSED"}, nil); err != nil {
		t.Fatalf("doRequest: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("server calls = %d, want 2 (one throttled + one success)", got)
	}
}

// TestCreateCampaignRejectsPastStartDate verifies a start date before today is
// rejected before any mutating call.
func TestCreateCampaignRejectsPastStartDate(t *testing.T) {
	srv := noPostServer(t)
	defer srv.Close()
	// Pin the clock so "past" is deterministic.
	now := func() time.Time { return time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC) }
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL(srv.URL), WithClock(now))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01", // before the pinned "today" of 2026-08-15
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "past") {
		t.Fatalf("err = %v, want past-start-date rejection", err)
	}
}

// TestCreateCampaignRejectsHugeBudget verifies an overflow-scale budget is
// rejected before any mutating call. There is no fixed major-unit cap anymore, so
// the offset-aware overflow guard is the one that must catch it: at offset 100 a
// 1e18 budget scales to 1e20, well past int64, and must be rejected.
func TestCreateCampaignRejectsHugeBudget(t *testing.T) {
	srv := noPostServer(t)
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          1e18,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "too large to represent exactly") {
		t.Fatalf("err = %v, want offset-aware overflow rejection", err)
	}
}

// TestCreateCampaignAcceptsLargeLowValueCurrencyBudget verifies that removing the
// fixed major-unit cap lets a valid budget in a low-value, zero-decimal currency
// (VND, offset 1) through: 100,000,001 VND is only a few thousand USD-equivalent
// but exceeded the old 100M major-unit cap. With offset 1 it stays 100,000,001
// minor units — well inside int64 — so it must be ACCEPTED.
func TestCreateCampaignAcceptsLargeLowValueCurrencyBudget(t *testing.T) {
	adsetCap := newBodyCapture()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Name lookup for campaign/ad-set reconciliation: no match, proceed with creation.
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Method == http.MethodGet:
			// VND account: zero-decimal, offset 1.
			_, _ = io.WriteString(w, `{"name":"x","currency":"VND"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			adsetCap.set(decodeBody(t, r))
			_, _ = io.WriteString(w, `{"id":"120200000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			_, _ = io.WriteString(w, `{"id":"creative_1"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad_1"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// CurrencyOffset omitted (0): derived from the VND preflight code (offset 1).
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		Objective:       "traffic",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          100_000_001,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err != nil {
		t.Fatalf("a large but sane VND budget must be accepted, got err = %v", err)
	}
	if got := adsetCap.get()["daily_budget"]; got != float64(100_000_001) {
		t.Errorf("daily_budget = %v, want 100000001 (VND offset 1, no ×100)", got)
	}
}

// TestCreateCampaignRejectsOffsetOverflowBeforeAnyPost verifies that a bogus
// large currency offset (supplied here as an explicit AccountConfig.CurrencyOffset
// override) that would push the scaled minor-unit value past int64 is rejected
// BEFORE any mutating call, rather than converting an out-of-range float to a
// wrapped int64. Note the DERIVED offset can never trigger this (it is at most
// 100), so an explicit override is the only path that can supply an overflow-scale
// offset — hence the guard is exercised via the explicit field.
func TestCreateCampaignRejectsOffsetOverflowBeforeAnyPost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			t.Errorf("unexpected POST to %s: overflow guard should fail first", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// Preflight returns an UNRECOGNIZED currency so the override-consistency
		// check is skipped and the explicit (absurd) offset is trusted — letting the
		// overflow guard be the thing under test.
		_, _ = io.WriteString(w, `{"name":"x","currency":"ZZZ"}`)
	}))
	defer srv.Close()

	// Explicit absurd offset that overflows int64 when scaled by the budget.
	c := NewClient(Credentials{AccessToken: "t"},
		AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 1000000000000000000},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", RegistrationURL: "https://x.example.org/e",
		GeoTargets: []string{"US"}, Budget: 1000, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "too large to represent exactly") {
		t.Fatalf("err = %v, want it to reject an offset-scaled overflow before mutation", err)
	}
}

// TestValidateRegistrationURLUppercaseScheme verifies an uppercase HTTPS scheme is
// accepted: Go's url.Parse normalizes the scheme to lowercase per RFC 3986, so the
// exact "https" comparison already matches "HTTPS://...".
func TestValidateRegistrationURLUppercaseScheme(t *testing.T) {
	for _, raw := range []string{"HTTPS://events.example.org/register", "HttpS://events.example.org/x"} {
		if err := validateRegistrationURL(raw); err != nil {
			t.Errorf("validateRegistrationURL(%q) = %v, want nil (scheme is case-insensitive)", raw, err)
		}
	}
}

// TestDoRequestReadsLargeSuccessBody verifies a success body larger than the
// old 64KiB drain cap is fully read (not truncated) and decoded.
func TestDoRequestReadsLargeSuccessBody(t *testing.T) {
	// Build a >64KiB JSON success body with a padded field plus the id.
	pad := strings.Repeat("x", 100<<10) // 100 KiB
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"pad":"`+pad+`","id":"123"}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"}, WithBaseURL(srv.URL))
	var out createResponse
	if err := c.doRequest(context.Background(), http.MethodGet, "/x", nil, &out); err != nil {
		t.Fatalf("doRequest: %v", err)
	}
	if out.ID != "123" {
		t.Errorf("id = %q, want 123 (body must not be truncated before the id field)", out.ID)
	}
}

// TestDoRequestRejectsOversizedResponse verifies the maxResponseBody memory cap:
// a success body LARGER than maxResponseBody fails with a "response exceeds"
// error rather than being silently truncated and mis-parsed. The body is
// streamed from a zero reader so the test never builds >10 MiB in memory.
func TestDoRequestRejectsOversizedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Stream just over the cap without allocating it: doRequest reads
		// maxResponseBody+1 and rejects when len > maxResponseBody.
		_, _ = io.CopyN(w, zeroReader{}, maxResponseBody+100)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"}, WithBaseURL(srv.URL))
	var out createResponse
	err := c.doRequest(context.Background(), http.MethodGet, "/x", nil, &out)
	if err == nil || !strings.Contains(err.Error(), "response exceeds") {
		t.Fatalf("err = %v, want a 'response exceeds' error for an oversized body", err)
	}
}

// zeroReader yields an endless stream of NUL bytes without allocating a buffer,
// so oversized-body tests stay fast and low-memory.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

// TestCreateCampaignPreSendDialErrorReturnsNoPartial is the counterpart to
// TestCreateCampaignAmbiguousTransportReturnsPartial: when the campaign-create
// POST fails with a PRE-SEND dial error (connection refused / no route — the
// request never left the client), isPreSendDialError makes doRequest return a
// plain wrapped error, createOutcomeAmbiguous is false, and CreateCampaign
// returns (nil, err) with NO partial/UNCONFIRMED result.
func TestCreateCampaignPreSendDialErrorReturnsNoPartial(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/campaigns") {
			// A connection-refused / no-route dial failure BEFORE any bytes are
			// sent (syscall.ECONNREFUSED is what isPreSendDialError keys on).
			return nil, &url.Error{
				Op:  "Post",
				URL: req.URL.String(),
				Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
			}
		}
		body := `{"name":"x","currency":"USD"}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "KubeCon", Project: "tlf", Objective: "traffic",
		RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
		Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil {
		t.Fatal("expected an error for a pre-send dial failure on campaign create")
	}
	if res != nil {
		t.Errorf("expected NO partial result for a pre-send dial error (nothing sent), got %+v", res)
	}
}

// TestValidateGeoTargetsDeduplicates verifies validateGeoTargets collapses
// case-insensitive duplicates in first-seen order: ["us","US","de","DE"] yields
// ["US","DE"], not the old duplicate-preserving ["US","US","DE","DE"].
func TestValidateGeoTargetsDeduplicates(t *testing.T) {
	got := validateGeoTargets([]string{"us", "US", " de ", "DE", "gb"})
	want := []string{"US", "DE", "GB"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("validateGeoTargets = %v, want %v (dedup, first-seen order)", got, want)
	}
}

// TestDoRequestOversizedNon2xxPreservesStatus verifies that an OVERSIZED non-2xx
// body still surfaces a typed *APIError carrying the status. Like a read failure,
// an oversized-body branch that stripped the status would mis-classify a mutating
// 3xx/5xx (create may have committed) as a definite failure.
func TestDoRequestOversizedNon2xxPreservesStatus(t *testing.T) {
	// Build the payload from maxResponseBody so it actually crosses the configured
	// cap (10 MiB today) and exercises the oversized-body branch — a fixed ~1 MiB
	// pad would take the ordinary path and pass even if that branch were broken.
	pad := strings.Repeat("x", maxResponseBody+1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError) // 5xx — create may have committed
		_, _ = io.WriteString(w, `{"pad":"`+pad+`"}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"},
		WithBaseURL(srv.URL), withRetryBaseDelay(time.Millisecond))
	var out createResponse
	err := c.doRequest(context.Background(), http.MethodPost, "/x", map[string]any{"a": 1}, &out)
	if err == nil {
		t.Fatal("expected an error for an oversized body, got nil")
	}
	var ae *APIError
	if !errors.As(err, &ae) {
		t.Fatalf("want *APIError preserving the status, got %T: %v", err, err)
	}
	if ae.StatusCode != http.StatusInternalServerError {
		t.Errorf("APIError.StatusCode = %d, want 500 (status must survive an oversized body)", ae.StatusCode)
	}
	if !createOutcomeAmbiguous(err) {
		t.Error("a mutating 500 with an oversized body must be classified ambiguous")
	}
}

// TestDoRequestOversized400StaysAmbiguous covers the status the 500 test above cannot.
//
// A 500 is ambiguous on status alone, so it passes whether or not the envelope was read —
// it cannot detect this defect. 400 is the status that decides the question: Meta reports
// rate limiting as an HTTP 400 carrying a Graph rate-limit code far more often than as a
// 429, and the oversized branch returns BEFORE the envelope is unmarshalled (and could not
// parse it anyway — the body is truncated at the cap). Without EnvelopeUnreadable this is a
// bare 400 with Code 0, which reads as a clean semantic rejection. A create classified that
// way has its claim released and is retried — against a campaign Meta may already have
// committed, so the retry duplicates a PAID campaign.
func TestDoRequestOversized400StaysAmbiguous(t *testing.T) {
	pad := strings.Repeat("x", maxResponseBody+1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// A 400 whose body WOULD have carried a rate-limit code, if we could read it.
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":4,"type":"OAuthException"},"pad":"`+pad+`"}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"},
		WithBaseURL(srv.URL), withRetryBaseDelay(time.Millisecond))
	var out createResponse
	err := c.doRequest(context.Background(), http.MethodPost, "/x", map[string]any{"a": 1}, &out)
	if err == nil {
		t.Fatal("expected an error for an oversized body, got nil")
	}
	var ae *APIError
	if !errors.As(err, &ae) {
		t.Fatalf("want *APIError, got %T: %v", err, err)
	}
	if ae.StatusCode != http.StatusBadRequest {
		t.Errorf("APIError.StatusCode = %d, want 400", ae.StatusCode)
	}
	if !ae.EnvelopeUnreadable {
		t.Error("an oversized non-2xx never read its envelope; the absent Code must be marked as unknown, not sent")
	}
	if !createOutcomeAmbiguous(err) {
		t.Error("a mutating 400 whose envelope could not be read must stay AMBIGUOUS — a throttle " +
			"is indistinguishable from a rejection here, and calling it a rejection duplicates a paid campaign")
	}
}

// TestDoRequestUnparseableBody400StaysAmbiguous is the sibling case on the read-error path.
//
// That path already carries a parsed envelope onto the APIError, which covers the common
// shape (a complete JSON body followed by a connection closed on a mismatched
// Content-Length). It does nothing when the truncation lands mid-JSON and the body does not
// parse: Code stays 0 and the result is the same bare 400 as the oversized branch. Same
// unknowable state, so it must classify the same way.
func TestDoRequestUnparseableBody400StaysAmbiguous(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Declare more than we send and truncate mid-object, so the read fails AND the
		// partial body cannot be unmarshalled into an envelope.
		w.Header().Set("Content-Length", "512")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"},
		WithBaseURL(srv.URL), withRetryBaseDelay(time.Millisecond))
	var out createResponse
	err := c.doRequest(context.Background(), http.MethodPost, "/x", map[string]any{"a": 1}, &out)
	if err == nil {
		t.Fatal("expected an error for a truncated body, got nil")
	}
	var ae *APIError
	if !errors.As(err, &ae) {
		t.Fatalf("want *APIError, got %T: %v", err, err)
	}
	if ae.Code != 0 {
		t.Fatalf("test setup is wrong: the body was supposed to be unparseable, but Code = %d", ae.Code)
	}
	if !ae.EnvelopeUnreadable {
		t.Error("a non-2xx whose truncated body did not parse must mark the missing Code as unknown")
	}
	if !createOutcomeAmbiguous(err) {
		t.Error("a mutating 400 whose envelope could not be parsed must stay AMBIGUOUS")
	}
}

// TestReadableRejection400StaysClean is the other half of the pair, and the one that stops
// EnvelopeUnreadable from being a blanket "every 400 is ambiguous" widening. When the
// envelope IS readable and carries a non-throttle code, Meta gave a definite answer and the
// create must stay a CLEAN failure — otherwise every genuine rejection would be reported as
// unconfirmed and an operator would be sent to Ads Manager to look for a campaign that was
// never created.
func TestReadableRejection400StaysClean(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":100,"type":"OAuthException","message":"Invalid parameter"}}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"},
		WithBaseURL(srv.URL), withRetryBaseDelay(time.Millisecond))
	var out createResponse
	err := c.doRequest(context.Background(), http.MethodPost, "/x", map[string]any{"a": 1}, &out)
	if err == nil {
		t.Fatal("expected an error for a 400, got nil")
	}
	var ae *APIError
	if !errors.As(err, &ae) {
		t.Fatalf("want *APIError, got %T: %v", err, err)
	}
	if ae.EnvelopeUnreadable {
		t.Error("the envelope parsed cleanly; marking it unreadable would make every rejection ambiguous")
	}
	if createOutcomeAmbiguous(err) {
		t.Error("a 400 carrying a readable non-throttle code is a definite rejection and must stay a clean failure")
	}
}

// TestDoRequestPropagatesBodyReadError verifies a truncated response (declared
// Content-Length larger than the body sent) is reported as an error, not a
// false success, even if the partial body would parse.
func TestDoRequestPropagatesBodyReadError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Advertise more bytes than we actually write, then hijack-close so the
		// client sees an unexpected EOF mid-body.
		w.Header().Set("Content-Length", "1000")
		_, _ = io.WriteString(w, `{"id":"123"}`)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, _, err := hj.Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"},
		WithBaseURL(srv.URL), withRetryBaseDelay(time.Millisecond))
	var out createResponse
	err := c.doRequest(context.Background(), http.MethodGet, "/x", nil, &out)
	if err == nil {
		t.Fatal("expected a read error, got nil (a truncated body must not be a success)")
	}
}

// TestDoRequestNon2xxReadErrorPreservesStatus verifies that when a NON-2xx
// response body fails to read, doRequest still surfaces a typed *APIError carrying
// the HTTP status (not a plain error). This matters for a mutating 3xx (surfaced
// because redirects aren't followed): the create may have committed, and
// createOutcomeAmbiguous classifies on the *APIError status — stripping it would
// silently turn an ambiguous create into a definite "failed".
func TestDoRequestNon2xxReadErrorPreservesStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "1000") // advertise more than we send
		w.WriteHeader(http.StatusFound)          // 302 — a mutating redirect, not followed
		_, _ = io.WriteString(w, `{"partial":`)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"},
		WithBaseURL(srv.URL), withRetryBaseDelay(time.Millisecond))
	var out createResponse
	err := c.doRequest(context.Background(), http.MethodPost, "/x", map[string]any{"a": 1}, &out)
	if err == nil {
		t.Fatal("expected a read error, got nil")
	}
	var ae *APIError
	if !errors.As(err, &ae) {
		t.Fatalf("want *APIError preserving the status, got %T: %v", err, err)
	}
	if ae.StatusCode != http.StatusFound {
		t.Errorf("APIError.StatusCode = %d, want 302 (status must survive a body-read failure)", ae.StatusCode)
	}
	// The whole point: a mutating 3xx with an unreadable body stays AMBIGUOUS.
	if !createOutcomeAmbiguous(err) {
		t.Error("a mutating 302 with an unreadable body must be classified ambiguous")
	}
}

// TestWithHTTPClientNilIsIgnored verifies a nil client doesn't clobber the
// default (which would panic on the next request).
func TestWithHTTPClientNilIsIgnored(t *testing.T) {
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"}, WithHTTPClient(nil))
	if c.httpClient == nil {
		t.Fatal("WithHTTPClient(nil) nil-ed the default http client")
	}
}

// TestNewClientTrimsCredentials verifies whitespace in AccountID/PageID/token is
// trimmed at construction so it can't produce a malformed request URL.
func TestNewClientTrimsCredentials(t *testing.T) {
	c := NewClient(Credentials{AccessToken: "  tok  "}, AccountConfig{AccountID: "  act_1  ", PageID: "  p  "})
	if c.creds.AccessToken != "tok" || c.account.AccountID != "act_1" || c.account.PageID != "p" {
		t.Errorf("credentials not trimmed: token=%q account=%q page=%q", c.creds.AccessToken, c.account.AccountID, c.account.PageID)
	}
}

// TestAdSetStartTimeTodayUsesBuffer verifies that a campaign starting today gets
// an ad-set start_time of now+buffer (not 00:00 UTC, which would be in the past),
// while a future start date uses start-of-day.
func TestAdSetStartTimeTodayUsesBuffer(t *testing.T) {
	now := time.Date(2026, 8, 15, 14, 30, 0, 0, time.UTC)

	// Start today: must be after now (buffered), not 00:00.
	today := time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC)
	got := adSetStartTime(today, now)
	parsed, err := time.Parse("2006-01-02T15:04:05-0700", got)
	if err != nil {
		t.Fatalf("unparseable start_time %q: %v", got, err)
	}
	if !parsed.After(now) {
		t.Errorf("today start_time = %q, want after now (%v)", got, now)
	}

	// Future date: start-of-day.
	future := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	if got := adSetStartTime(future, now); got != "2026-09-01T00:00:00+0000" {
		t.Errorf("future start_time = %q, want 2026-09-01T00:00:00+0000", got)
	}
}

// TestValidateGeoTargetsExcludesSanctioned verifies Meta-ineligible countries
// (comprehensively sanctioned CU/IR/KP, plus RU and SY excluded on Meta ads-
// eligibility grounds) are dropped even though they're valid ISO codes.
func TestValidateGeoTargetsExcludesSanctioned(t *testing.T) {
	got := validateGeoTargets([]string{"US", "IR", "KP", "CU", "SY", "RU", "DE"})
	for _, bad := range []string{"IR", "KP", "CU", "SY", "RU"} {
		if contains(got, bad) {
			t.Errorf("ineligible country %s leaked into %v", bad, got)
		}
	}
	if !contains(got, "US") || !contains(got, "DE") {
		t.Errorf("valid countries dropped: %v", got)
	}
}

// TestCreateCampaignRejectsAllSanctionedGeos verifies that when every supplied
// geo is invalid/sanctioned, CreateCampaign errors instead of silently
// falling back to US.
func TestCreateCampaignRejectsAllSanctionedGeos(t *testing.T) {
	srv := noPostServer(t)
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"IR", "KP"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "no usable geo targets") {
		t.Fatalf("err = %v, want all-sanctioned-geos rejection (no silent US fallback)", err)
	}
}

// TestCreateCampaignRejectsRussiaOnlyGeo verifies that a Russia-only target is
// rejected at preflight (no mutating HTTP call) rather than passing preflight and
// failing at the ad-set step after the campaign already exists. RU is Meta-
// ineligible per Meta's ads policy, so it must be handled identically to the
// comprehensively-sanctioned geos (no silent fallback to US).
func TestCreateCampaignRejectsRussiaOnlyGeo(t *testing.T) {
	srv := noPostServer(t)
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"RU"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "no usable geo targets") {
		t.Fatalf("err = %v, want Russia-only rejection at preflight (no silent US fallback)", err)
	}
}

// TestCreateCampaignAdFailureSurfacesOrphanCreative verifies that when the
// creative is created but the subsequent /ads call fails (non-fatally), the
// created creative's id is surfaced in the failure step rather than discarded,
// so the orphaned creative is visible for cleanup/reuse.
func TestCreateCampaignAdFailureSurfacesOrphanCreative(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		// /ads fails with a plain (non-context) error → non-fatal per-variant path.
		if strings.HasSuffix(req.URL.Path, "/ads") {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"bad ad"}}`)),
				Request:    req,
			}, nil
		}
		body := `{"id":"120100000000012"}`
		switch {
		case req.Method == http.MethodGet && strings.Contains(req.URL.RawQuery, "filtering="):
			// Campaign/ad-set name-reconciliation lookups: no existing match, so
			// creation proceeds normally.
			body = `{"data":[]}`
		case req.Method == http.MethodGet:
			body = `{"name":"x"}`
		case strings.HasSuffix(req.URL.Path, "/campaigns"):
			body = `{"id":"120100000000001"}`
		case strings.HasSuffix(req.URL.Path, "/adsets"):
			body = `{"id":"120200000000001"}`
		case strings.HasSuffix(req.URL.Path, "/adcreatives"):
			body = `{"id":"creative_777"}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	// Ad failure is non-fatal: campaign still returns.
	if err != nil {
		t.Fatalf("ad failure should be non-fatal, got err: %v", err)
	}
	if res == nil {
		t.Fatal("expected a non-nil result on non-fatal ad failure")
	}
	var found bool
	for _, s := range res.Steps {
		if strings.Contains(s, "orphaned creative: creative_777") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a step surfacing the orphaned creative id, got steps: %v", res.Steps)
	}
}

// TestTruncate verifies the rune-aware truncate clips at max runes with an
// ellipsis (multi-byte safe) without converting the whole string to []rune.
func TestTruncate(t *testing.T) {
	cases := []struct {
		in   string
		max  int
		want string
	}{
		{"hello", 3, "hel…"},
		{"hello", 5, "hello"},
		{"hello", 10, "hello"},
		{"héllo", 2, "hé…"},
		{"日本語テスト", 3, "日本語…"},
		{"", 3, ""},
	}
	for _, c := range cases {
		if got := truncate(c.in, c.max); got != c.want {
			t.Errorf("truncate(%q,%d) = %q, want %q", c.in, c.max, got, c.want)
		}
	}
}

// TestCurrencyOffsetForAuthoritativeMap verifies the supported-currency map is the
// source of truth: known two-decimal and zero-decimal codes resolve to their
// factor, while any code NOT in the map (blank, or a well-formed-but-unknown code
// like "ZZZ"/"XYZ") returns ok=false so the caller fails closed rather than
// guessing 100.
func TestCurrencyOffsetForAuthoritativeMap(t *testing.T) {
	known := map[string]int64{
		"USD": 100, "usd": 100, " EUR ": 100, "GBP": 100, "BRL": 100, "AED": 100,
		// A sampling of the broader Meta-supported two-decimal set.
		"ARS": 100, "NGN": 100, "PKR": 100, "EGP": 100,
		// Zero-decimal (offset 1) per Meta's Marketing API currency table —
		// including IDR/HUF/COP/CRC/TWD, which have minor units in general ISO
		// usage but are billed in whole units by Meta.
		"JPY": 1, "KRW": 1, "CLP": 1, "VND": 1, "XOF": 1,
		"IDR": 1, "HUF": 1, "COP": 1, "CRC": 1, "TWD": 1,
	}
	for code, want := range known {
		got, ok := currencyOffsetFor(code)
		if !ok || got != want {
			t.Errorf("currencyOffsetFor(%q) = (%d,%v), want (%d,true)", code, got, ok, want)
		}
	}
	for _, code := range []string{"", "   ", "ZZZ", "XYZ", "US", "US$", "123"} {
		if got, ok := currencyOffsetFor(code); ok {
			t.Errorf("currencyOffsetFor(%q) = (%d,true), want ok=false (not in supported-currency map)", code, got)
		}
	}
}

// TestCreateCampaignRejectsUnknownCurrencyBeforeAnyPost verifies that when the
// preflight returns a well-formed but UNSUPPORTED currency code (ZZZ) and no
// explicit CurrencyOffset override is set, CreateCampaign fails BEFORE any mutating
// call (0 POSTs) rather than treating the unknown code as a two-decimal default and
// risking a 100× over-encoded budget for a new/zero-decimal currency.
func TestCreateCampaignRejectsUnknownCurrencyBeforeAnyPost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			t.Errorf("unexpected POST to %s: an unknown currency must fail before mutation", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"name":"x","currency":"ZZZ"}`)
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100"},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", RegistrationURL: "https://x.example.org/e",
		GeoTargets: []string{"US"}, Budget: 5, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "unsupported or missing currency code") {
		t.Fatalf("err = %v, want it to reject the unknown ZZZ currency before mutation", err)
	}
}

// TestCreateCampaignRejectsUserinfoURLBeforeAnyPost verifies a RegistrationURL that
// embeds userinfo (basic-auth user[:password]@host) is rejected at preflight,
// before any mutating call — so a password can't be forwarded as the creative click
// URL or echoed in the success step.
func TestCreateCampaignRejectsUserinfoURLBeforeAnyPost(t *testing.T) {
	for _, raw := range []string{
		urlWithUserinfo("https", "user", "pass", "events.example.org/register"),
		"https://user@events.example.org/register",
	} {
		srv := noPostServer(t)
		c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
			WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
		_, err := c.CreateCampaign(context.Background(), CampaignInput{
			EventName: "E", Project: "tlf", RegistrationURL: raw,
			GeoTargets: []string{"US"}, Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
			Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
		})
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "embedded credentials") {
			t.Fatalf("url %q: err = %v, want embedded-credentials rejection", raw, err)
		}
	}
}

// TestValidateRegistrationURLRejectsUserinfo verifies the helper rejects userinfo
// directly (unit-level).
func TestValidateRegistrationURLRejectsUserinfo(t *testing.T) {
	for _, raw := range []string{
		urlWithUserinfo("https", "user", "pass", "events.example.org/x"),
		"https://user@events.example.org/x",
	} {
		if err := validateRegistrationURL(raw); err == nil || !strings.Contains(err.Error(), "embedded credentials") {
			t.Errorf("validateRegistrationURL(%q) = %v, want embedded-credentials rejection", raw, err)
		}
	}
}

// TestCreateCampaignRejectsMalformedAccountIDBeforeAnyPost verifies a non-empty but
// malformed AccountID (wrong shape, or containing path delimiters / traversal) is
// rejected before any mutating call, so it can't redirect a Graph request.
func TestCreateCampaignRejectsMalformedAccountIDBeforeAnyPost(t *testing.T) {
	for _, id := range []string{"12345", "act_", "act_12/34", "act_..", "act_12?x", "act_12#y", "acct_123"} {
		srv := noPostServer(t)
		c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: id, PageID: "100", CurrencyOffset: 100},
			WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
		_, err := c.CreateCampaign(context.Background(), CampaignInput{
			EventName: "E", Project: "tlf", RegistrationURL: "https://x.example.org/e",
			GeoTargets: []string{"US"}, Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
			Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
		})
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("AccountID %q: err = %v, want malformed-AccountID rejection", id, err)
		}
	}
}

// TestCreateCampaignRejectsMalformedPageIDBeforeAnyPost verifies a non-empty but
// non-numeric PageID is rejected before any mutating call, so a bad Page id can't
// create a campaign+ad set that then orphans when the creative fails.
func TestCreateCampaignRejectsMalformedPageIDBeforeAnyPost(t *testing.T) {
	for _, id := range []string{"PAGE99", "12a", "12/34", ".."} {
		srv := noPostServer(t)
		c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: id, CurrencyOffset: 100},
			WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
		_, err := c.CreateCampaign(context.Background(), CampaignInput{
			EventName: "E", Project: "tlf", RegistrationURL: "https://x.example.org/e",
			GeoTargets: []string{"US"}, Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
			Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
		})
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "PageID") || !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("PageID %q: err = %v, want malformed-PageID rejection", id, err)
		}
	}
}

// TestCreateCampaignRejectsMalformedPixelIDBeforeAnyPost verifies a non-empty but
// non-numeric PixelID (for a conversions objective that requires it) is rejected
// before any mutating call, so a bad pixel id can't create a campaign that then
// orphans when the promoted object is rejected at ad-set time.
func TestCreateCampaignRejectsMalformedPixelIDBeforeAnyPost(t *testing.T) {
	srv := noPostServer(t)
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "12345", CurrencyOffset: 100},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", Objective: "conversions", PixelID: "PIX9",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"}, Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil || !strings.Contains(err.Error(), "pixelID") || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("err = %v, want malformed-pixelID rejection before mutation", err)
	}
}

// metaDisclosureInput returns a minimal valid CreateCampaign input for the
// Instagram/DSA validation tests below. Every field other than the disclosure
// fields under test is valid, so a rejection can only come from the guard being
// exercised — not from unrelated input validation failing first.
func metaDisclosureInput() CampaignInput {
	return CampaignInput{
		EventName: "E", Project: "tlf", RegistrationURL: "https://x.example.org/e",
		GeoTargets: []string{"US"}, Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	}
}

// TestCreateCampaignRejectsMalformedInstagramUserIDBeforeAnyPost verifies a non-empty
// but non-numeric InstagramUserID is rejected before any mutating call. The IGSID is
// only consumed at the creative POST, which runs AFTER the campaign and ad set exist
// and treats a 4xx as a non-fatal per-variant failure — so without this gate a
// malformed value yields a created_degraded campaign with no publishable ad: a
// billable resource that can never serve. noPostServer fails the test on any POST, so
// this binds the rejection to "before the first mutating call", not merely "errors".
func TestCreateCampaignRejectsMalformedInstagramUserIDBeforeAnyPost(t *testing.T) {
	for _, id := range []string{"IG99", "1784a", "17841/40", "..", "-1", "1.5"} {
		srv := noPostServer(t)
		c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "12345", CurrencyOffset: 100},
			WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
		in := metaDisclosureInput()
		in.InstagramUserID = id
		_, err := c.CreateCampaign(context.Background(), in)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "instagramUserId") || !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("InstagramUserID %q: err = %v, want malformed-instagramUserId rejection", id, err)
		}
	}
}

// TestCreateCampaignAcceptsValidAndAbsentInstagramUserID verifies the guard does NOT
// turn an optional field into a required one: a well-formed numeric IGSID is accepted,
// and so is an empty one (a Facebook-only campaign) and a whitespace-only one (which
// trims to empty). These run against the full field server, so they must reach the
// mutating calls and succeed.
func TestCreateCampaignAcceptsValidAndAbsentInstagramUserID(t *testing.T) {
	for _, tc := range []struct{ name, id string }{
		{"valid numeric IGSID", "17841400000000000"},
		{"empty (Facebook-only)", ""},
		{"whitespace-only trims to empty", "   "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adsetCap, creativeCap := newBodyCapture(), newBodyCapture()
			srv := metaFieldServer(t, adsetCap, creativeCap)
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "tok"},
				AccountConfig{AccountID: "act_777", PageID: "987654321", CurrencyOffset: 100},
				WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
			in := metaFieldInput()
			in.InstagramUserID = tc.id
			if _, err := c.CreateCampaign(context.Background(), in); err != nil {
				t.Fatalf("CreateCampaign error: %v", err)
			}
		})
	}
}

// TestCreateCampaignRejectsOneSidedDSAPairBeforeAnyPost verifies that supplying exactly
// one of the two EU DSA disclosures is rejected before any mutating call. Meta requires
// BOTH to publish an ad set targeting a regulated location (docs/api-catalog.md), so a
// one-sided pair is deterministically incomplete — it either gets the ad set rejected
// after the campaign exists or leaves it unpublishable. Unlike Meta's other publish-time
// requirements, one-sidedness is knowable at validation time. noPostServer binds the
// rejection to "before the first mutating call".
func TestCreateCampaignRejectsOneSidedDSAPairBeforeAnyPost(t *testing.T) {
	for _, tc := range []struct{ name, beneficiary, payor, wantSupplied, wantMissing string }{
		{"beneficiary only", "The Linux Foundation", "", "dsaBeneficiary", "dsaPayor"},
		{"payor only", "", "LF Projects, LLC", "dsaPayor", "dsaBeneficiary"},
		// A whitespace-only counterpart trims to absent, so it is still one-sided and
		// must be rejected — not smuggled through as a blank string Meta would reject.
		{"beneficiary with whitespace-only payor", "The Linux Foundation", "  \t ", "dsaBeneficiary", "dsaPayor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := noPostServer(t)
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "12345", CurrencyOffset: 100},
				WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
			in := metaDisclosureInput()
			in.DSABeneficiary, in.DSAPayor = tc.beneficiary, tc.payor
			_, err := c.CreateCampaign(context.Background(), in)
			if err == nil || !strings.Contains(err.Error(), "EU DSA disclosures are incomplete") {
				t.Fatalf("err = %v, want one-sided DSA rejection", err)
			}
			// The message must name which side was supplied and which is missing; a
			// transposed message would misdirect the operator to add the field they
			// already sent. Asserting both names also fails a guard that reported the
			// pair generically.
			if !strings.Contains(err.Error(), tc.wantSupplied+" was supplied without "+tc.wantMissing) {
				t.Errorf("err = %v, want it to name %q supplied without %q", err, tc.wantSupplied, tc.wantMissing)
			}
		})
	}
}

// TestCreateCampaignAcceptsBothOrNeitherDSADisclosure verifies the guard rejects ONLY the
// one-sided case: both present is the regulated flow and both absent is the ordinary
// non-regulated flow, and neither may be broken by this validation. Both run against the
// full field server, so they must reach the mutating calls and succeed.
func TestCreateCampaignAcceptsBothOrNeitherDSADisclosure(t *testing.T) {
	for _, tc := range []struct{ name, beneficiary, payor string }{
		{"both present (regulated)", "The Linux Foundation", "LF Projects, LLC"},
		{"both absent (non-regulated)", "", ""},
		{"both whitespace-only trim to absent", "  ", "\t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adsetCap, creativeCap := newBodyCapture(), newBodyCapture()
			srv := metaFieldServer(t, adsetCap, creativeCap)
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "tok"},
				AccountConfig{AccountID: "act_777", PageID: "987654321", CurrencyOffset: 100},
				WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
			in := metaFieldInput()
			in.DSABeneficiary, in.DSAPayor = tc.beneficiary, tc.payor
			if _, err := c.CreateCampaign(context.Background(), in); err != nil {
				t.Fatalf("CreateCampaign error: %v", err)
			}
		})
	}
}

// TestCreateCampaignPreflightErrorUnwrapsToAPIError verifies that when the account
// preflight fails with a Graph 4xx AND CurrencyOffset is unset (so the failure is
// fatal at offset resolution), the returned error still unwraps to *APIError via
// errors.As — i.e. the preflight error is wrapped with %w, not flattened with %s.
func TestCreateCampaignPreflightErrorUnwrapsToAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			t.Errorf("unexpected POST to %s: offset resolution should fail first", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"Invalid account","type":"OAuthException","code":100,"fbtrace_id":"ABC"}}`)
	}))
	defer srv.Close()

	// CurrencyOffset unset (0): the preflight failure becomes fatal at offset
	// resolution, and that returned error must carry the *APIError chain.
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100"},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", RegistrationURL: "https://x.example.org/e",
		GeoTargets: []string{"US"}, Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants: []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil {
		t.Fatalf("expected an error when the preflight fails")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v (%T), want it to unwrap to *APIError via errors.As", err, err)
	}
	if apiErr.StatusCode != http.StatusBadRequest {
		t.Errorf("unwrapped APIError.StatusCode = %d, want 400", apiErr.StatusCode)
	}
	if apiErr.FBTraceID != "ABC" {
		t.Errorf("unwrapped APIError.FBTraceID = %q, want ABC", apiErr.FBTraceID)
	}
}

// TestBuildPlacementTargetingRejectsMessengerInbox verifies that enabling the
// Messenger Inbox placement (removed from Meta Ads in Nov 2025) is rejected,
// rather than producing a v25.0 ad-set request that fails after the campaign
// already exists.
func TestBuildPlacementTargetingRejectsMessengerInbox(t *testing.T) {
	on := true
	_, err := buildPlacementTargeting(Placement{MessengerInbox: &on})
	if err == nil {
		t.Fatal("expected an error enabling MessengerInbox, got nil")
	}
	if !strings.Contains(err.Error(), "messengerInbox") {
		t.Errorf("error = %v, want it to name messengerInbox", err)
	}
}

// TestNoFollowRedirectPolicy verifies the client force-disables redirect
// following: the default client gets CheckRedirect=noFollow, and a WithHTTPClient-
// supplied client's policy is overridden by building a FRESH client (an
// http.Client must not be copied after first use), preserving the caller's
// reusable Transport/Timeout without mutating the caller's client. Following a 3xx
// on a mutating POST could carry an already-sent create to a different target.
func TestNoFollowRedirectPolicy(t *testing.T) {
	// Default client.
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "p1"})
	if c.httpClient.CheckRedirect == nil {
		t.Fatal("default client has no CheckRedirect — redirects would be followed")
	}
	if err := c.httpClient.CheckRedirect(nil, nil); err != http.ErrUseLastResponse {
		t.Errorf("CheckRedirect = %v, want http.ErrUseLastResponse (no-follow)", err)
	}

	// Inject a client that ALREADY carries a caller-supplied redirect policy (a
	// sentinel) plus a distinctive Transport and Timeout. This proves (a) the
	// override is unconditional (a "fill only nil callbacks" impl would preserve the
	// sentinel and re-enable following), (b) the reusable Transport/Timeout are
	// carried onto the fresh client, and (c) the caller's client is not mutated and
	// is NOT the same pointer (no value-copy of an http.Client after first use).
	sentinel := errors.New("caller-sentinel-redirect-policy")
	callerTransport := &http.Transport{}
	caller := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return sentinel },
		Transport:     callerTransport,
		Timeout:       17 * time.Second,
	}
	c2 := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "p1"},
		WithHTTPClient(caller))
	if c2.httpClient == caller {
		t.Fatal("client reused the caller's *http.Client — must build a fresh one (no copy-after-use)")
	}
	if c2.httpClient.CheckRedirect == nil {
		t.Fatal("injected client's CheckRedirect was not overridden")
	}
	if err := c2.httpClient.CheckRedirect(nil, nil); err != http.ErrUseLastResponse {
		t.Errorf("injected client's CheckRedirect = %v, want http.ErrUseLastResponse (unconditional override)", err)
	}
	if c2.httpClient.Transport != callerTransport {
		t.Error("fresh client did not preserve the caller's Transport")
	}
	if c2.httpClient.Timeout != 17*time.Second {
		t.Errorf("fresh client Timeout = %v, want the caller's 17s", c2.httpClient.Timeout)
	}
	// The caller's client is untouched.
	if err := caller.CheckRedirect(nil, nil); err != sentinel {
		t.Errorf("caller's CheckRedirect was mutated: got %v, want the untouched sentinel", err)
	}
}

// TestCreateCampaign_ThrottledNameLookupIsUnconfirmed is the end-to-end half of the 429
// classification. The unit table proves createOutcomeAmbiguous's verdict; this proves the
// verdict actually reaches the caller as a PARTIAL RESULT with the "verify in Ads Manager"
// step, rather than a bare error that reads like "nothing happened".
//
// The distinction is the whole point of the name lookup: it exists to establish that the
// campaign name is ABSENT, and a lookup that never got past Meta's throttle establishes
// nothing. Handing that back as a clean failure tells the operator the opposite of what is
// known.
func TestCreateCampaign_ThrottledNameLookupIsUnconfirmed(t *testing.T) {
	// atomic: the handler runs on net/http's goroutine while the assertions below run on
	// the test goroutine. Returning from CreateCampaign is not a happens-before edge for a
	// plain int, so -race reports this — and the neighbouring call-count tests already use
	// atomics for exactly this reason.
	var gets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets.Add(1)
			// No Retry-After: the client falls back to its (shrunk) capped backoff and
			// exhausts the retry budget, which is the state under test.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"User request limit reached","type":"OAuthException","code":17}}`)
			return
		}
		t.Errorf("no mutating call may be attempted after an unresolved name lookup; got %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()), withRetryBaseDelay(time.Millisecond))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
		// The lookup is gated on this flag (false everywhere today), so without it the
		// create runs unconditionally and this path is never entered.
		ReconcileByName: true,
	})
	if err == nil {
		t.Fatal("expected the throttled lookup to surface as an error")
	}
	if n := gets.Load(); n < 2 {
		t.Errorf("the lookup was retried %d time(s); the test must exercise an EXHAUSTED retry budget", n)
	}
	if res == nil {
		t.Fatal("a throttled lookup must return an UNCONFIRMED partial result, not (nil, err): the caller cannot tell whether the name is absent")
	}
	if !strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("error = %q, want it marked UNCONFIRMED", err.Error())
	}
	var sawStep bool
	for _, step := range res.Steps {
		if strings.Contains(step, "UNCONFIRMED") && strings.Contains(step, "Ads Manager") {
			sawStep = true
		}
	}
	if !sawStep {
		t.Errorf("Steps = %q, want one telling the operator to verify in Ads Manager before retrying", res.Steps)
	}
}

// TestCreateOutcomeAmbiguous_3xxIsAmbiguous verifies a mutating 3xx (now surfaced
// as an APIError because redirect following is disabled) is classified AMBIGUOUS
// alongside 5xx — Meta may have committed the create before returning the redirect,
// so a caller must not treat it as a definite failure and blind-retry (duplicate).
// A definite 4xx stays non-ambiguous.
func TestCreateOutcomeAmbiguous_3xxIsAmbiguous(t *testing.T) {
	cases := []struct {
		status int
		want   bool
	}{
		{http.StatusFound, true},               // 302 — redirect, not followed
		{http.StatusTemporaryRedirect, true},   // 307
		{http.StatusInternalServerError, true}, // 500
		{http.StatusBadGateway, true},          // 502
		{http.StatusBadRequest, false},         // 400 — definite rejection
		{http.StatusNotFound, false},           // 404
		{http.StatusTooManyRequests, true},     // 429 — retry budget exhausted; a throttle is not a rejection
	}
	// Meta reports throttling as an HTTP 400 carrying a Graph rate-limit CODE at least
	// as often as it reports a 429, and doRequest already retries both. A status-only
	// check would classify the exhausted 400 form as a definite rejection — releasing
	// the claim on a create that may have committed.
	codeCases := []struct {
		code int
		want bool
	}{
		{4, true},     // application request-limit reached
		{17, true},    // user request-limit reached
		{32, true},    // page-level throttling
		{341, true},   // temporary app-level limit
		{613, true},   // ad-account rate limit
		{80004, true}, // business-use-case throttling (Marketing API)
		{100, false},  // invalid parameter — a genuine rejection
		{190, false},  // invalid access token — a genuine rejection
		{0, false},    // no Graph envelope at all
	}
	for _, tc := range codeCases {
		err := &APIError{StatusCode: http.StatusBadRequest, Code: tc.code, Method: http.MethodPost, Path: "/campaigns"}
		if got := createOutcomeAmbiguous(err); got != tc.want {
			t.Errorf("createOutcomeAmbiguous(400 with Graph code %d) = %v, want %v", tc.code, got, tc.want)
		}
	}

	for _, tc := range cases {
		err := &APIError{StatusCode: tc.status, Method: http.MethodPost, Path: "/campaigns"}
		if got := createOutcomeAmbiguous(err); got != tc.want {
			t.Errorf("createOutcomeAmbiguous(APIError{%d}) = %v, want %v", tc.status, got, tc.want)
		}
	}

	// The 3xx-ambiguity is gated on a MUTATING method: a GET redirect is not a
	// create, so it must NOT be UNCONFIRMED. A 5xx stays ambiguous regardless of
	// method (the server may have committed before erroring). Matches the reddit
	// client's contract.
	methodCases := []struct {
		method string
		status int
		want   bool
	}{
		{http.MethodGet, http.StatusFound, false},               // GET 302 — not a create
		{http.MethodGet, http.StatusInternalServerError, true},  // GET 500 — still ambiguous
		{http.MethodPost, http.StatusFound, true},               // POST 302 — mutating redirect
		{http.MethodDelete, http.StatusTemporaryRedirect, true}, // DELETE 307 — mutating
		// 429 is NOT method-gated: on a mutating call Meta may have shed the request
		// after committing, and on the name-lookup GET a throttle leaves ABSENCE
		// unestablished, which is the thing that lookup exists to establish.
		{http.MethodGet, http.StatusTooManyRequests, true},
		{http.MethodPost, http.StatusTooManyRequests, true},
	}
	for _, tc := range methodCases {
		err := &APIError{StatusCode: tc.status, Method: tc.method, Path: "/campaigns"}
		if got := createOutcomeAmbiguous(err); got != tc.want {
			t.Errorf("createOutcomeAmbiguous(APIError{%s %d}) = %v, want %v", tc.method, tc.status, got, tc.want)
		}
	}
}

func TestUpdateCampaignStatus_PostsStatusToNode(t *testing.T) {
	// Capture the request over a channel (like bodyCapture) so the handler-goroutine writes
	// happen-before the test-goroutine reads — race-safe under `go test -race`.
	type req struct{ method, path, status string }
	gotCh := make(chan req, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeBody(t, r)
		status, _ := body["status"].(string)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true}`)
		gotCh <- req{r.Method, r.URL.Path, status}
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))

	if err := c.UpdateCampaignStatus(context.Background(), "23847290", StatusPaused); err != nil {
		t.Fatalf("UpdateCampaignStatus: %v", err)
	}
	got := <-gotCh
	if got.method != http.MethodPost || got.path != "/23847290" {
		t.Errorf("request = %s %s, want POST /23847290", got.method, got.path)
	}
	if got.status != StatusPaused {
		t.Errorf("status = %q, want %q", got.status, StatusPaused)
	}
}

// TestUpdateCampaignAndChildrenStatus_CascadesToTree verifies the campaign, its ad set, and
// each discovered ad are all POSTed to the new status (Meta PAUSES all three at creation).
func TestUpdateCampaignAndChildrenStatus_CascadesToTree(t *testing.T) {
	type req struct{ method, path, status string }
	gotCh := make(chan req, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/ads") {
			gotCh <- req{r.Method, r.URL.Path, ""}
			_, _ = io.WriteString(w, `{"data":[{"id":"111"},{"id":"222"}]}`)
			return
		}
		body := decodeBody(t, r)
		status, _ := body["status"].(string)
		gotCh <- req{r.Method, r.URL.Path, status}
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))

	if err := c.UpdateCampaignAndChildrenStatus(context.Background(), "23847290", "999", StatusActive); err != nil {
		t.Fatalf("UpdateCampaignAndChildrenStatus: %v", err)
	}
	close(gotCh)
	posts := map[string]string{}
	sawAdsGet := false
	for r := range gotCh {
		if r.method == http.MethodGet {
			sawAdsGet = strings.HasSuffix(r.path, "/999/ads")
			continue
		}
		posts[r.path] = r.status
	}
	for _, p := range []string{"/23847290", "/999", "/111", "/222"} {
		if posts[p] != StatusActive {
			t.Errorf("POST %s status = %q, want ACTIVE", p, posts[p])
		}
	}
	if !sawAdsGet {
		t.Error("did not GET /999/ads to discover the ads")
	}
}

// TestUpdateCampaignAndChildrenStatus_ActivateNoAdSetRejected verifies activating with no ad
// set id is refused before any request (the tree can't be made servable).
func TestUpdateCampaignAndChildrenStatus_ActivateNoAdSetRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no API call should happen: %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	if err := c.UpdateCampaignAndChildrenStatus(context.Background(), "23847290", "", StatusActive); err == nil {
		t.Fatal("expected an error activating a campaign with no ad set id")
	}
}

func TestUpdateCampaignStatus_ValidatesInput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no API call should happen for invalid input: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	cases := map[string]struct{ id, status string }{
		"empty id":    {"", StatusPaused},
		"non-numeric": {"camp_x", StatusActive},
		"bad status":  {"123", "RUNNING"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if err := c.UpdateCampaignStatus(context.Background(), tc.id, tc.status); err == nil {
				t.Errorf("%s: expected a validation error", name)
			}
		})
	}
}

// TestUpdateCampaignStatus_2xxOversizedBodyIsSuccess verifies a status update (which decodes
// no response) treats a 2xx with an unreadable/oversized body as SUCCESS, not an ambiguous
// transportError — otherwise the toggle would be reported unconfirmed even though Meta
// confirmed it.
func TestUpdateCampaignStatus_2xxOversizedBodyIsSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		// Write far more than the response cap; UpdateCampaignStatus decodes no body.
		_, _ = w.Write([]byte(`{"x":"` + strings.Repeat("A", maxResponseBody+100) + `"}`))
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	if err := c.UpdateCampaignStatus(context.Background(), "23847290", StatusPaused); err != nil {
		t.Errorf("a 2xx status update with an oversized body must succeed (nothing to decode), got: %v", err)
	}
}

// TestUpdateCampaignAndChildrenStatus_TruncatedDiscoveryFails verifies a `next` link present
// with no advanceable `after` cursor fails the toggle rather than silently truncating ad
// discovery — otherwise the service would persist ACTIVE while undiscovered ads stay PAUSED.
func TestUpdateCampaignAndChildrenStatus_TruncatedDiscoveryFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/ads") {
			// A `next` link but NO cursors.after → cannot advance safely → incomplete.
			_, _ = io.WriteString(w, `{"data":[{"id":"111"}],"paging":{"next":"https://graph.example/next","cursors":{}}}`)
			return
		}
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	// PAUSE: the campaign gate is flipped before ad discovery, so an incomplete discovery is a
	// partial application (Unconfirmed). Either way, truncation must FAIL, not silently succeed.
	err := c.UpdateCampaignAndChildrenStatus(context.Background(), "23847290", "999", StatusPaused)
	if err == nil {
		t.Fatal("expected an error when ad discovery cannot be completed")
	}
	var unconf interface{ Unconfirmed() bool }
	if !errors.As(err, &unconf) || !unconf.Unconfirmed() {
		t.Errorf("incomplete discovery after the campaign was paused must be Unconfirmed(), got %T: %v", err, err)
	}
}

// TestUpdateCampaignAndChildrenStatus_AbsentDataFieldFails verifies that a 2xx ad-discovery
// response whose `data` field is ABSENT or null fails closed rather than reading as a
// fully-enumerated zero-ad page. A malformed `{}` body would otherwise let the cascade report
// success without updating any ads — flipping the campaign ACTIVE while ads stay PAUSED.
func TestUpdateCampaignAndChildrenStatus_AbsentDataFieldFails(t *testing.T) {
	for name, adsBody := range map[string]string{
		"empty object": `{}`,
		"null data":    `{"data":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/ads") {
					_, _ = io.WriteString(w, adsBody) // 2xx but no usable data field
					return
				}
				_, _ = io.WriteString(w, `{"success":true}`)
			}))
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
			err := c.UpdateCampaignAndChildrenStatus(context.Background(), "23847290", "999", StatusPaused)
			if err == nil {
				t.Fatalf("%s: a 2xx discovery with no data field must fail closed, not report zero ads", name)
			}
		})
	}
	// A genuine empty page ({"data":[]}, no next) is NOT an error — it means the ad set has no ads.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/ads") {
			_, _ = io.WriteString(w, `{"data":[]}`)
			return
		}
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	if err := c.UpdateCampaignAndChildrenStatus(context.Background(), "23847290", "999", StatusPaused); err != nil {
		t.Fatalf("a genuine empty ad page ({\"data\":[]}) must succeed, got: %v", err)
	}
}

// TestListAdIDs_PagesViaCursorNotRawNextURL verifies paging advances via the opaque `after`
// cursor (built into our own path) and never reuses Meta's raw paging.next URL — so a
// credential in paging.next can't leak into the request path or a logged error. It also
// asserts a second page's ads are collected.
func TestUpdateCampaignAndChildrenStatus_PagesViaCursor(t *testing.T) {
	// Capture the ad-discovery queries over a buffered channel so the handler-goroutine writes
	// happen-before the test-goroutine reads (race-safe under `go test -race`).
	queryCh := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/ads") {
			queryCh <- r.URL.RawQuery
			if r.URL.Query().Get("after") == "" {
				// Page 1: one ad + a next link whose URL carries a secret; cursor "CUR2".
				_, _ = io.WriteString(w, `{"data":[{"id":"111"}],"paging":{"next":"https://graph.example/x?access_token=SECRET&after=CUR2","cursors":{"after":"CUR2"}}}`)
			} else {
				// Page 2 (after=CUR2): one more ad, no next.
				_, _ = io.WriteString(w, `{"data":[{"id":"222"}],"paging":{"cursors":{"after":"CUR2"}}}`)
			}
			return
		}
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	if err := c.UpdateCampaignAndChildrenStatus(context.Background(), "23847290", "999", StatusActive); err != nil {
		t.Fatalf("UpdateCampaignAndChildrenStatus: %v", err)
	}
	close(queryCh)
	var adGetPaths []string
	for q := range queryCh {
		adGetPaths = append(adGetPaths, q)
	}
	if len(adGetPaths) != 2 {
		t.Fatalf("expected 2 ad-discovery GETs (paged), got %d: %v", len(adGetPaths), adGetPaths)
	}
	// The second page's query must carry after=CUR2 and NOT the raw next URL's secret.
	if !strings.Contains(adGetPaths[1], "after=CUR2") {
		t.Errorf("page 2 query = %q, want it built from the after cursor", adGetPaths[1])
	}
	for _, q := range adGetPaths {
		if strings.Contains(q, "SECRET") || strings.Contains(q, "access_token") {
			t.Errorf("ad-discovery query leaked a credential from paging.next: %q", q)
		}
	}
}

// TestUpdateCampaignAndChildrenStatus_UnusableAdIDFails verifies a discovered ad with a
// missing/non-numeric id FAILS the toggle (fail-closed) rather than being silently skipped
// (which would persist ACTIVE while that ad stays PAUSED).
func TestUpdateCampaignAndChildrenStatus_UnusableAdIDFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/ads") {
			_, _ = io.WriteString(w, `{"data":[{"id":"not-numeric"}],"paging":{}}`)
			return
		}
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	// PAUSE so the campaign gate mutates before ad discovery → a no-usable-id failure is a
	// partial application (Unconfirmed). Either way it must FAIL, not skip the ad silently.
	err := c.UpdateCampaignAndChildrenStatus(context.Background(), "23847290", "999", StatusPaused)
	if err == nil {
		t.Fatal("expected an error when a discovered ad has no usable id")
	}
	var unconf interface{ Unconfirmed() bool }
	if !errors.As(err, &unconf) || !unconf.Unconfirmed() {
		t.Errorf("a no-usable-id ad after the campaign was paused must be Unconfirmed(), got %T: %v", err, err)
	}
}

// TestUpdateCampaignAndChildrenStatus_ActivateOrdersChildrenBeforeCampaign verifies that on
// ACTIVATE the ad set + ads are updated BEFORE the campaign is flipped ACTIVE (children stay
// gated by the paused campaign until the final flip, so a partial failure serves nothing).
func TestUpdateCampaignAndChildrenStatus_ActivateOrdersChildrenBeforeCampaign(t *testing.T) {
	orderCh := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/ads") {
			orderCh <- "ads-get"
			_, _ = io.WriteString(w, `{"data":[{"id":"111"}],"paging":{}}`)
			return
		}
		switch r.URL.Path {
		case "/23847290":
			orderCh <- "campaign"
		case "/999":
			orderCh <- "adset"
		case "/111":
			orderCh <- "ad"
		}
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	if err := c.UpdateCampaignAndChildrenStatus(context.Background(), "23847290", "999", StatusActive); err != nil {
		t.Fatalf("UpdateCampaignAndChildrenStatus: %v", err)
	}
	close(orderCh)
	var seq []string
	for s := range orderCh {
		seq = append(seq, s)
	}
	if len(seq) == 0 || seq[len(seq)-1] != "campaign" {
		t.Fatalf("campaign must be flipped LAST on activate; sequence = %v", seq)
	}
	for _, s := range seq[:len(seq)-1] {
		if s == "campaign" {
			t.Errorf("campaign was updated before its children on activate; sequence = %v", seq)
		}
	}
}

// TestUpdateCampaignAndChildrenStatus_ActivateDefiniteChildFailureIsClean verifies that on
// ACTIVATE, a DEFINITE (4xx) failure on a child (before the campaign flip) is a clean error —
// nothing is serving yet, so it must NOT be reported Unconfirmed.
func TestUpdateCampaignAndChildrenStatus_ActivateDefiniteChildFailureIsClean(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/23847290" { // campaign flip must NOT happen if a child failed first
			t.Errorf("campaign flipped despite a failed child on activate")
		}
		if r.URL.Path == "/999" { // ad set POST returns a definite 400
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	err := c.UpdateCampaignAndChildrenStatus(context.Background(), "23847290", "999", StatusActive)
	if err == nil {
		t.Fatal("expected an error on a definite child failure")
	}
	var unconf interface{ Unconfirmed() bool }
	if errors.As(err, &unconf) && unconf.Unconfirmed() {
		t.Errorf("a definite child failure before the campaign flip must NOT be Unconfirmed, got: %v", err)
	}
}

// (The former TestUpdateCampaignAndChildrenStatus_ActivateZeroAdsRejected is superseded by
// TestUpdateCampaignAndChildrenStatus_ActivateZeroAdsIsNotServable above: with the discover-first
// restructuring, zero ads is refused BEFORE any mutation as a clean ErrCampaignNotServable → 409,
// no longer a post-ad-set-flip Unconfirmed partial.)

// TestPartialCascadeError_MessageDoesNotAssertCampaignChanged verifies the reconciliation
// message no longer hardcodes "campaign status changed" (untrue when a creative/ad fails
// before the campaign flip on the activate path).
func TestPartialCascadeError_MessageDoesNotAssertCampaignChanged(t *testing.T) {
	e := &partialCascadeError{stage: "ad", err: errStub("boom")}
	if strings.Contains(e.Error(), "campaign status changed") {
		t.Errorf("message must not assert the campaign changed: %q", e.Error())
	}
	if !strings.Contains(e.Error(), "partially applied") {
		t.Errorf("message should state the change is partially applied: %q", e.Error())
	}
}

type errStub string

func (e errStub) Error() string { return string(e) }

// TestUpdateCampaignAndChildrenStatus_ActivateDiscoveryFailsIsCleanBeforeAnyMutation: on
// ACTIVATE, ad discovery (a GET) now runs BEFORE any mutation, so a discovery failure means
// NOTHING changed upstream — a clean, DEFINITE failure (not Unconfirmed). This is the
// discover-first contract: the campaign is still paused and no ad/ad-set was touched, so a
// retry is safe and the operator gets a deterministic failure rather than a "verify" 503.
func TestUpdateCampaignAndChildrenStatus_ActivateDiscoveryFailsIsCleanBeforeAnyMutation(t *testing.T) {
	var mutated bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/ads") {
			w.WriteHeader(http.StatusForbidden) // definite 403 on discovery, BEFORE any mutation
			return
		}
		if r.Method == http.MethodPost {
			mutated = true // any POST here would mean we mutated before discovering — a bug
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	err := c.UpdateCampaignAndChildrenStatus(context.Background(), "23847290", "999", StatusActive)
	if err == nil {
		t.Fatal("expected an error when discovery fails on activate")
	}
	if mutated {
		t.Error("discover-first: no ad/ad-set POST must happen before ad discovery on activate")
	}
	// Nothing was mutated, so the outcome must NOT be Unconfirmed — it is a clean, retry-safe failure.
	var unconf interface{ Unconfirmed() bool }
	if errors.As(err, &unconf) && unconf.Unconfirmed() {
		t.Errorf("a discovery failure BEFORE any mutation must be a clean (not Unconfirmed) error, got: %v", err)
	}
}

// TestUpdateCampaignAndChildrenStatus_ActivateDiscovery5xxIsCleanBeforeAnyMutation verifies the
// same for a 5xx: a pre-mutation READ (discovery GET) failure is classified CLEAN, not routed
// through createOutcomeAmbiguous (which is for mutating calls that may have committed). Nothing
// was applied, so the operator gets a deterministic failure, not a spurious "verify" 503.
func TestUpdateCampaignAndChildrenStatus_ActivateDiscovery5xxIsCleanBeforeAnyMutation(t *testing.T) {
	var mutated bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/ads") {
			w.WriteHeader(http.StatusBadGateway) // 5xx on discovery, BEFORE any mutation
			return
		}
		if r.Method == http.MethodPost {
			mutated = true
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	err := c.UpdateCampaignAndChildrenStatus(context.Background(), "23847290", "999", StatusActive)
	if err == nil {
		t.Fatal("expected an error when discovery returns 5xx on activate")
	}
	if mutated {
		t.Error("discover-first: nothing must be POSTed before discovery")
	}
	var unconf interface{ Unconfirmed() bool }
	if errors.As(err, &unconf) && unconf.Unconfirmed() {
		t.Errorf("a pre-mutation 5xx discovery failure must be CLEAN, not Unconfirmed: %v", err)
	}
	// Assert via the DISPATCHER's classifier too: IsOutcomeUnconfirmed unwraps with errors.As,
	// so a %w-wrapped transportError/5xx cause would still read as ambiguous → a spurious 503.
	// The clean path stringizes the cause (%v) to break that chain; guard against a regression.
	if IsOutcomeUnconfirmed(err) {
		t.Errorf("IsOutcomeUnconfirmed must be false for a clean pre-mutation discovery failure: %v", err)
	}
}

// TestUpdateCampaignAndChildrenStatus_ActivateZeroAdsIsNotServable: on ACTIVATE, an ad set with
// zero ads is refused BEFORE any mutation with ErrCampaignNotServable (→ dispatcher 409), and
// nothing is POSTed — so a degraded zero-ads campaign converges to a deterministic reprovision
// error rather than looping on a 503 that re-POSTs the ad set each retry.
func TestUpdateCampaignAndChildrenStatus_ActivateZeroAdsIsNotServable(t *testing.T) {
	var mutated bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/ads") {
			_, _ = io.WriteString(w, `{"data":[]}`) // genuine empty page: the ad set has no ads
			return
		}
		if r.Method == http.MethodPost {
			mutated = true
		}
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	err := c.UpdateCampaignAndChildrenStatus(context.Background(), "23847290", "999", StatusActive)
	if err == nil {
		t.Fatal("activating an ad set with zero ads must be refused")
	}
	if !IsNotServable(err) {
		t.Errorf("zero-ads activate must be ErrCampaignNotServable (→ 409), got %T: %v", err, err)
	}
	if mutated {
		t.Error("zero-ads activate must be refused BEFORE any mutation (nothing POSTed)")
	}
	// It must NOT be Unconfirmed — nothing changed, so it is a clean deterministic failure.
	var unconf interface{ Unconfirmed() bool }
	if errors.As(err, &unconf) && unconf.Unconfirmed() {
		t.Errorf("zero-ads not-servable must be clean, not Unconfirmed: %v", err)
	}
}

// TestUpdateCampaignAndChildrenStatus_PauseUpdatesCampaignFirst proves the PAUSE-ordering
// invariant: the campaign gate is flipped BEFORE the ad set/ads, so delivery stops immediately
// even if a later child update fails. A future reorder that paused children first would break
// this — the test would then see the ad set POST before the campaign POST.
func TestUpdateCampaignAndChildrenStatus_PauseUpdatesCampaignFirst(t *testing.T) {
	orderCh := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/ads") {
			orderCh <- "ads-get"
			_, _ = io.WriteString(w, `{"data":[{"id":"111"}],"paging":{}}`)
			return
		}
		switch r.URL.Path {
		case "/23847290":
			orderCh <- "campaign"
		case "/999":
			orderCh <- "adset"
		case "/111":
			orderCh <- "ad"
		}
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	if err := c.UpdateCampaignAndChildrenStatus(context.Background(), "23847290", "999", StatusPaused); err != nil {
		t.Fatalf("UpdateCampaignAndChildrenStatus (pause): %v", err)
	}
	close(orderCh)
	var seq []string
	for s := range orderCh {
		seq = append(seq, s)
	}
	if len(seq) == 0 || seq[0] != "campaign" {
		t.Fatalf("campaign gate must be flipped FIRST on pause; sequence = %v", seq)
	}
}

// TestFindCampaignByName_Match verifies that a campaign name lookup returns the
// matched campaign's ID when found.
func TestFindCampaignByName_Match(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"data":[{"id":"120100000000123","status":"PAUSED","objective":"OUTCOME_TRAFFIC"}]}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}))
	id, err := c.findCampaignByName(context.Background(), "act_1", "My Campaign", "OUTCOME_TRAFFIC")
	if err != nil {
		t.Fatalf("findCampaignByName error: %v", err)
	}
	if id != "120100000000123" {
		t.Errorf("id = %q, want 120100000000123", id)
	}
}

// TestFindByName_NonNumericIDIsAmbiguousNotUsable pins the interpolation gate on BOTH
// lookups. A matched id goes straight into a request path ("/{campaignID}/adsets",
// "/{adSetID}/ads"), so non-empty is not the same as safe — this client already gates every
// other id-interpolating call on numericIDRE. The classification matters as much as the
// rejection: a resource with this name DOES exist upstream, so the error must be ambiguous
// (errLookupAmbiguous → UNCONFIRMED), never a clean "absent" that lets a retry duplicate it.
func TestFindByName_NonNumericIDIsAmbiguousNotUsable(t *testing.T) {
	for _, bad := range []string{"camp_123", "123/../../me", "123?fields=x", "12 3"} {
		t.Run(bad, func(t *testing.T) {
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body, _ := json.Marshal(map[string]any{"data": []map[string]string{
					{"id": bad, "status": "PAUSED", "objective": "OUTCOME_TRAFFIC"},
				}})
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(string(body))),
					Request:    req,
				}, nil
			})
			c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
				WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}))

			id, err := c.findCampaignByName(context.Background(), "act_1", "My Campaign", "OUTCOME_TRAFFIC")
			if id != "" {
				t.Errorf("findCampaignByName returned an unusable id %q for interpolation", id)
			}
			if !errors.Is(err, errLookupAmbiguous) {
				t.Errorf("findCampaignByName error must be ambiguous, got %v", err)
			}

			id, err = c.findAdSetByName(context.Background(), "120100000000123", "My Ad Set")
			if id != "" {
				t.Errorf("findAdSetByName returned an unusable id %q for interpolation", id)
			}
			if !errors.Is(err, errLookupAmbiguous) {
				t.Errorf("findAdSetByName error must be ambiguous, got %v", err)
			}
		})
	}
}

// TestFindCampaignByName_NoMatch verifies that a campaign name lookup returns
// empty string and nil error when no campaign is found.
func TestFindCampaignByName_NoMatch(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"data":[]}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}))
	id, err := c.findCampaignByName(context.Background(), "act_1", "My Campaign", "OUTCOME_TRAFFIC")
	if err != nil {
		t.Fatalf("findCampaignByName error: %v", err)
	}
	if id != "" {
		t.Errorf("id = %q, want empty string", id)
	}
}

// TestFindCampaignByName_MalformedData verifies that a lookup returning a 2xx
// with no data field is treated as a non-recoverable error — fail closed.
func TestFindCampaignByName_MalformedData(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}))
	id, err := c.findCampaignByName(context.Background(), "act_1", "My Campaign", "OUTCOME_TRAFFIC")
	if err == nil {
		t.Fatal("findCampaignByName error = nil, want non-nil error for malformed response")
	}
	if id != "" {
		t.Errorf("id = %q, want empty string on error", id)
	}
	if !strings.Contains(err.Error(), "cannot confirm absence") {
		t.Errorf("error message = %q, want 'cannot confirm absence'", err.Error())
	}
}

// TestFindByName_UnfinishableEnumerationIsAmbiguous verifies that a lookup which
// cannot finish enumerating — a next link with no cursor, or the page cap reached
// with pages still pending — is errLookupAmbiguous, NOT a clean failure. Both mean
// unexamined matches may remain, so absence is unconfirmed; classifying either as
// clean lets the dispatcher release the claim and the retry re-POST the same
// deterministic name, duplicating a PAID campaign.
func TestFindByName_UnfinishableEnumerationIsAmbiguous(t *testing.T) {
	tests := []struct {
		name string
		// body returns the response for the nth request (0-indexed).
		body func(n int) string
		want string
	}{
		{
			name: "next link with no cursor",
			body: func(int) string {
				return `{"data":[],"paging":{"next":"http://meta.test/next","cursors":{"after":"  "}}}`
			},
			want: "no cursor",
		},
		{
			name: "page cap reached with pages pending",
			// Every page advertises another, so the loop exits on the cap with
			// `after` still set.
			body: func(n int) string {
				return fmt.Sprintf(`{"data":[],"paging":{"next":"http://meta.test/next","cursors":{"after":"cur%d"}}}`, n)
			},
			want: "exceeded",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, lookup := range []string{"campaign", "adset"} {
				n := 0
				rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					body := tc.body(n)
					n++
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
						Request:    req,
					}, nil
				})
				c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
					WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}))

				var id string
				var err error
				if lookup == "campaign" {
					id, err = c.findCampaignByName(context.Background(), "act_1", "My Campaign", "OUTCOME_TRAFFIC")
				} else {
					id, err = c.findAdSetByName(context.Background(), "120100000000123", "My Ad Set")
				}
				if err == nil {
					t.Fatalf("%s lookup error = nil, want ambiguous error", lookup)
				}
				if id != "" {
					t.Errorf("%s lookup id = %q, want empty on error", lookup, id)
				}
				if !errors.Is(err, errLookupAmbiguous) {
					t.Errorf("%s lookup error must wrap errLookupAmbiguous, got %v", lookup, err)
				}
				// The classification only matters because createOutcomeAmbiguous reads it:
				// assert the consequence, not just the sentinel.
				if !createOutcomeAmbiguous(err) {
					t.Errorf("%s lookup: createOutcomeAmbiguous = false, want true for %v", lookup, err)
				}
				if !strings.Contains(err.Error(), tc.want) {
					t.Errorf("%s lookup error = %q, want it to mention %q", lookup, err.Error(), tc.want)
				}
			}
		})
	}
}

// TestRedactCredentialsHandlesPaddedBearerToken pins the alternative-detection order
// inside redactCredentials. Base64 padding puts '=' INSIDE a bearer token, so deciding
// which regex alternative fired by searching for a "=" or ":" delimiter splits the match
// at the padding and emits most of the credential followed by "[REDACTED]" — a leak that
// LOOKS redacted, which is worse than an obvious one because it survives review.
func TestRedactCredentialsHandlesPaddedBearerToken(t *testing.T) {
	const padded = "QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo="
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"padded bearer", "Authorization: Bearer " + padded, "Authorization: Bearer [REDACTED]"},
		{"double-padded bearer", "Bearer QUJDRA==", "Bearer [REDACTED]"},
		{"unpadded bearer", "Bearer abcDEF123", "Bearer [REDACTED]"},
		{"lowercase scheme", "bearer " + padded, "bearer [REDACTED]"},
		{"query pair keeps the key", "access_token=EAAlive123&x=1", "access_token=[REDACTED]&x=1"},
		// The regex consumes the whitespace around the delimiter, so the redacted form
		// is tighter than the input. That is fine — this is a diagnostic snippet, not
		// re-parseable JSON.
		{"json member keeps the key", `{"client_secret": "s3cr3t"}`, `{"client_secret":[REDACTED]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := redactCredentials(tc.in)
			if got != tc.want {
				t.Errorf("redactCredentials(%q) = %q, want %q", tc.in, got, tc.want)
			}
			// Belt-and-braces: no fragment of the padded token may survive anywhere.
			if strings.Contains(tc.in, padded) && strings.Contains(got, padded[:8]) {
				t.Errorf("token prefix survived redaction: %q", got)
			}
		})
	}
}

// TestCreateCampaignLookup4xxIsStillUnconfirmed pins the case most likely to be
// "tightened" back into a clean failure, because it reads like one: Meta cleanly
// rejected the lookup GET, and a GET creates nothing.
//
// It is not the create that is in question. The lookup exists to establish that the
// campaign NAME IS ABSENT, and a rejected lookup establishes nothing about absence —
// exactly as little as a timeout does. Return (nil, err) here and
// IsOutcomeUnconfirmed goes false, the dispatcher records a clean failure and
// releases the retained partial, and the next dispatch POSTs the same deterministic
// name into an account where Meta enforces no name uniqueness. The cost of being
// wrong in this direction is a duplicate PAID campaign; in the other, one look in
// Ads Manager.
func TestCreateCampaignLookup4xxIsStillUnconfirmed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"bad filter","type":"OAuthException","code":100}}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", Objective: "traffic",
		RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
		Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
		ReconcileByName: true,
	})
	if err == nil {
		t.Fatal("expected an error for a 4xx campaign name lookup")
	}
	if res == nil {
		t.Fatal("a 4xx lookup returned (nil, err), so the campaign name is discarded and the " +
			"dispatcher will release the retained partial — the next dispatch re-POSTs the same " +
			"name and duplicates a PAID campaign. It must return the name-carrying partial.")
	}
	if res.CampaignName == "" {
		t.Error("the partial carries no CampaignName, so a retry has nothing to reconcile against")
	}
	if !strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("error = %q, want it marked UNCONFIRMED: a rejected lookup confirms nothing about absence", err)
	}
	if !createOutcomeAmbiguous(err) {
		t.Error("createOutcomeAmbiguous is false, so IsOutcomeUnconfirmed is too and the " +
			"dispatcher treats this as a clean failure regardless of the message")
	}
}

// TestCreateCampaignLookupMalformed2xxReturnsUnconfirmed verifies that a
// malformed-but-2xx lookup response (Meta responded, but the body can't confirm
// absence) is classified ambiguous — an UNCONFIRMED partial, not a clean failure —
// because Meta DID receive and answer the request.
func TestCreateCampaignLookupMalformed2xxReturnsUnconfirmed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// 2xx with no "data" field: cannot confirm absence.
			_, _ = io.WriteString(w, `{}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", Objective: "traffic",
		RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
		Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
		ReconcileByName: true,
	})
	if err == nil {
		t.Fatal("expected an error for a malformed 2xx campaign name lookup")
	}
	if res == nil || res.CampaignName == "" {
		t.Fatalf("expected a non-nil partial result carrying the campaign name, got %+v", res)
	}
	if !anyStepContains(res.Steps, "UNCONFIRMED") {
		t.Errorf("expected an UNCONFIRMED step, got %v", res.Steps)
	}
}

// TestCreateCampaignReusesExistingByName verifies that when a campaign with the
// given name already exists, CreateCampaign reuses its ID instead of creating a
// new one.
func TestCreateCampaignReusesExistingByName(t *testing.T) {
	var mu sync.Mutex
	campaignPostCount := 0
	adSetPostCount := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"id":"120100000000012"}`
		switch {
		// The two by-name lookups are BOTH filtering GETs, so they must be told apart by
		// path — /{account}/campaigns vs /{campaignID}/adsets. Answering both with the
		// same campaign-shaped payload would make findAdSetByName "find" the campaign id
		// as an ad set, skip the ad set POST entirely, and leave the reconciliation path
		// this test exists to cover (existing campaign + a genuinely new ad set) unexercised.
		case req.Method == http.MethodGet && strings.Contains(req.URL.RawQuery, "filtering") &&
			strings.HasSuffix(req.URL.Path, "/campaigns"):
			// Existing campaign found by name.
			body = `{"data":[{"id":"120200000000123","status":"PAUSED","objective":"OUTCOME_TRAFFIC"}]}`
		case req.Method == http.MethodGet && strings.Contains(req.URL.RawQuery, "filtering") &&
			strings.HasSuffix(req.URL.Path, "/adsets"):
			// No ad set under that campaign yet: the reuse path must still CREATE one.
			body = `{"data":[],"paging":{}}`
		case req.Method == http.MethodGet:
			body = `{"name":"x"}`
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/campaigns"):
			// Track POST attempts — should NOT be called for reused campaign.
			mu.Lock()
			campaignPostCount++
			mu.Unlock()
			body = `{"id":"120100000000099"}`
		case strings.HasSuffix(req.URL.Path, "/adsets"):
			mu.Lock()
			adSetPostCount++
			mu.Unlock()
			body = `{"id":"120200000000001"}`
		case strings.HasSuffix(req.URL.Path, "/adcreatives"):
			body = `{"id":"creative_1"}`
		case strings.HasSuffix(req.URL.Path, "/ads"):
			body = `{"id":"ad_1"}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
		ReconcileByName: true,
	})
	if err != nil {
		t.Fatalf("CreateCampaign error: %v", err)
	}
	if res.CampaignID != "120200000000123" {
		t.Errorf("campaign id = %q, want 120200000000123", res.CampaignID)
	}
	// The reconciliation this feature exists for: reuse the campaign, but still create
	// the ad set that does not exist under it. An ad set id equal to the campaign id
	// would mean the two lookups were conflated.
	if res.AdSetID != "120200000000001" {
		t.Errorf("ad set id = %q, want 120200000000001 (a NEW ad set created under the reused campaign)", res.AdSetID)
	}
	mu.Lock()
	campaignPosts, adSetPosts := campaignPostCount, adSetPostCount
	mu.Unlock()
	if campaignPosts != 0 {
		t.Errorf("campaign POST called %d times, want 0 (should reuse by name)", campaignPosts)
	}
	if adSetPosts != 1 {
		t.Errorf("ad set POST called %d times, want 1 (no ad set exists yet under the reused campaign)", adSetPosts)
	}
	if !anyStepContains(res.Steps, "Campaign already exists by name") {
		t.Errorf("expected 'Campaign already exists by name' step, got %v", res.Steps)
	}
}

// TestCreateCampaignReusesExistingAdSetByName covers the other half of the reuse path:
// the campaign was reconciled by name AND an ad set already exists under it (a prior
// attempt got that far). The existing ad set id must be adopted and the ad set POST must
// not be issued at all.
func TestCreateCampaignReusesExistingAdSetByName(t *testing.T) {
	var mu sync.Mutex
	campaignPostCount := 0
	adSetPostCount := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"id":"120100000000012"}`
		switch {
		case req.Method == http.MethodGet && strings.Contains(req.URL.RawQuery, "filtering") &&
			strings.HasSuffix(req.URL.Path, "/campaigns"):
			body = `{"data":[{"id":"120200000000123","status":"PAUSED","objective":"OUTCOME_TRAFFIC"}]}`
		case req.Method == http.MethodGet && strings.Contains(req.URL.RawQuery, "filtering") &&
			strings.HasSuffix(req.URL.Path, "/adsets"):
			// A prior attempt already created the ad set under this campaign.
			body = `{"data":[{"id":"120300000000456","status":"PAUSED"}],"paging":{}}`
		case req.Method == http.MethodGet:
			body = `{"name":"x"}`
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/campaigns"):
			mu.Lock()
			campaignPostCount++
			mu.Unlock()
			body = `{"id":"120100000000099"}`
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/adsets"):
			mu.Lock()
			adSetPostCount++
			mu.Unlock()
			body = `{"id":"120200000000099"}`
		case strings.HasSuffix(req.URL.Path, "/adcreatives"):
			body = `{"id":"creative_1"}`
		case strings.HasSuffix(req.URL.Path, "/ads"):
			body = `{"id":"ad_1"}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
		ReconcileByName: true,
	})
	if err != nil {
		t.Fatalf("CreateCampaign error: %v", err)
	}
	if res.AdSetID != "120300000000456" {
		t.Errorf("ad set id = %q, want 120300000000456 (the pre-existing ad set)", res.AdSetID)
	}
	mu.Lock()
	campaignPosts, adSetPosts := campaignPostCount, adSetPostCount
	mu.Unlock()
	if campaignPosts != 0 {
		t.Errorf("campaign POST called %d times, want 0", campaignPosts)
	}
	if adSetPosts != 0 {
		t.Errorf("ad set POST called %d times, want 0 (an ad set already exists by name)", adSetPosts)
	}
	if !anyStepContains(res.Steps, "Ad set already exists by name") {
		t.Errorf("expected 'Ad set already exists by name' step, got %v", res.Steps)
	}
}

// TestCreateCampaignSkipsAdSetLookupForFreshCampaign pins the gate on the ad-set
// reconciliation: when the campaign is created by THIS call, its id was allocated by Meta
// moments ago, so no prior attempt can have parented an ad set to it. Issuing the lookup
// anyway would be a network call that can only return empty — but can still fail and
// strand the campaign as an orphan. Assert no adsets filtering GET is made.
func TestCreateCampaignSkipsAdSetLookupForFreshCampaign(t *testing.T) {
	var mu sync.Mutex
	adSetLookups := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"id":"120100000000012"}`
		switch {
		case req.Method == http.MethodGet && strings.Contains(req.URL.RawQuery, "filtering") &&
			strings.HasSuffix(req.URL.Path, "/campaigns"):
			// No existing campaign by that name: this call creates one.
			body = `{"data":[],"paging":{}}`
		case req.Method == http.MethodGet && strings.Contains(req.URL.RawQuery, "filtering") &&
			strings.HasSuffix(req.URL.Path, "/adsets"):
			mu.Lock()
			adSetLookups++
			mu.Unlock()
			body = `{"data":[],"paging":{}}`
		case req.Method == http.MethodGet:
			body = `{"name":"x"}`
		case strings.HasSuffix(req.URL.Path, "/campaigns"):
			body = `{"id":"120200000000999"}`
		case strings.HasSuffix(req.URL.Path, "/adsets"):
			body = `{"id":"120200000000001"}`
		case strings.HasSuffix(req.URL.Path, "/adcreatives"):
			body = `{"id":"creative_1"}`
		case strings.HasSuffix(req.URL.Path, "/ads"):
			body = `{"id":"ad_1"}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
		ReconcileByName: true,
	})
	if err != nil {
		t.Fatalf("CreateCampaign error: %v", err)
	}
	if res.AdSetID != "120200000000001" {
		t.Errorf("ad set id = %q, want adset_1", res.AdSetID)
	}
	mu.Lock()
	lookups := adSetLookups
	mu.Unlock()
	if lookups != 0 {
		t.Errorf("ad set by-name lookup issued %d times, want 0 for a campaign created by this call", lookups)
	}
}

// TestFindCampaignByName_PaginationEmptyFirstPage verifies that an empty first
// page with a next link does NOT trick the lookup into reporting "no match" — it
// follows pagination and finds a match on a later page. This guards against
// false absence when Meta's filtering returns an empty first page but has more
// results under pagination.
func TestFindCampaignByName_PaginationEmptyFirstPage(t *testing.T) {
	// callOrder is written from the RoundTripper's goroutine and read by the test's, so it
	// carries its own mutex rather than relying on the client happening to make these calls
	// sequentially — -race reasons about happens-before edges, not observed interleaving.
	var mu sync.Mutex
	callOrder := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		callOrder++
		order := callOrder
		mu.Unlock()
		body := ""
		switch {
		case order == 1 && strings.Contains(req.URL.RawQuery, "filtering"):
			// First call: empty page with a next link.
			body = `{"data":[],"paging":{"cursors":{"after":"CUR2"},"next":"https://graph.example/x?after=CUR2"}}`
		case order == 2 && strings.Contains(req.URL.RawQuery, "filtering"):
			// Second call: match on second page.
			body = `{"data":[{"id":"120300000000456","status":"PAUSED","objective":"OUTCOME_TRAFFIC"}],"paging":{}}`
		default:
			t.Errorf("unexpected call %d: %s %s", order, req.Method, req.URL.Path)
			return &http.Response{StatusCode: http.StatusNotFound}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}))
	id, err := c.findCampaignByName(context.Background(), "act_1", "My Campaign", "OUTCOME_TRAFFIC")
	if err != nil {
		t.Fatalf("findCampaignByName error: %v", err)
	}
	if id != "120300000000456" {
		t.Errorf("id = %q, want 120300000000456 (from second page)", id)
	}
	mu.Lock()
	calls := callOrder
	mu.Unlock()
	if calls != 2 {
		t.Errorf("made %d calls, want 2 (pagination followed)", calls)
	}
}

// TestFindCampaignByName_PaginationNoMatchMultiplePages verifies that pagination
// is exhausted even when there's no match, and the function returns empty string
// when fully enumerated with no match found.
func TestFindCampaignByName_PaginationNoMatchMultiplePages(t *testing.T) {
	// callOrder is written from the RoundTripper's goroutine and read by the test's, so it
	// carries its own mutex rather than relying on the client happening to make these calls
	// sequentially — -race reasons about happens-before edges, not observed interleaving.
	var mu sync.Mutex
	callOrder := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		callOrder++
		order := callOrder
		mu.Unlock()
		body := ""
		switch {
		case order == 1 && strings.Contains(req.URL.RawQuery, "filtering"):
			// First call: empty page with a next link.
			body = `{"data":[],"paging":{"cursors":{"after":"CUR2"},"next":"https://graph.example/x?after=CUR2"}}`
		case order == 2 && strings.Contains(req.URL.RawQuery, "filtering"):
			// Second call: still empty, no next link — fully enumerated.
			body = `{"data":[],"paging":{}}`
		default:
			t.Errorf("unexpected call %d: %s %s", order, req.Method, req.URL.Path)
			return &http.Response{StatusCode: http.StatusNotFound}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}))
	id, err := c.findCampaignByName(context.Background(), "act_1", "My Campaign", "OUTCOME_TRAFFIC")
	if err != nil {
		t.Fatalf("findCampaignByName error: %v", err)
	}
	if id != "" {
		t.Errorf("id = %q, want empty string (no match after exhausting all pages)", id)
	}
	mu.Lock()
	calls := callOrder
	mu.Unlock()
	if calls != 2 {
		t.Errorf("made %d calls, want 2 (pagination exhausted)", calls)
	}
}

// TestFindCampaignByName_PaginationUsesCursorNotRawURL verifies that pagination
// advances via the opaque `after` cursor built into our path, never reusing Meta's
// raw paging.next URL — so a credential in paging.next can't leak into the request
// path. Mirrors the listAdIDs pagination security model.
func TestFindCampaignByName_PaginationUsesCursorNotRawURL(t *testing.T) {
	// callOrder is written from the RoundTripper's goroutine and read by the test's, so it
	// carries its own mutex rather than relying on the client happening to make these calls
	// sequentially — -race reasons about happens-before edges, not observed interleaving.
	var mu sync.Mutex
	callOrder := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		callOrder++
		order := callOrder
		mu.Unlock()
		body := ""
		switch {
		case order == 1 && strings.Contains(req.URL.RawQuery, "filtering"):
			// First call: empty page with a next link that would carry a credential.
			body = `{"data":[],"paging":{"cursors":{"after":"OPAQUE_CURSOR"},"next":"https://graph.example/x?access_token=SECRET&after=OPAQUE_CURSOR"}}`
		case order == 2 && strings.Contains(req.URL.RawQuery, "filtering"):
			// Second call: verify the URL does NOT contain the credential.
			if strings.Contains(req.URL.RawQuery, "access_token") || strings.Contains(req.URL.RawQuery, "SECRET") {
				t.Errorf("pagination leaked credential into query string: %q", req.URL.RawQuery)
			}
			if !strings.Contains(req.URL.RawQuery, "after=OPAQUE_CURSOR") {
				t.Errorf("pagination did not use the cursor; query: %q", req.URL.RawQuery)
			}
			body = `{"data":[{"id":"120400000000789","status":"PAUSED","objective":"OUTCOME_TRAFFIC"}]}`
		default:
			t.Errorf("unexpected call %d: %s %s", order, req.Method, req.URL.Path)
			return &http.Response{StatusCode: http.StatusNotFound}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}))
	id, err := c.findCampaignByName(context.Background(), "act_1", "My Campaign", "OUTCOME_TRAFFIC")
	if err != nil {
		t.Fatalf("findCampaignByName error: %v", err)
	}
	if id != "120400000000789" {
		t.Errorf("id = %q, want 120400000000789", id)
	}
}

// TestFindCampaignByName_MultipleMatchesAmbiguous verifies that when multiple
// campaigns have the same name, the lookup fails closed (returns error) rather
// than silently selecting the first one. This prevents attaching to an unrelated
// campaign when names are not unique.
func TestFindCampaignByName_MultipleMatchesAmbiguous(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"data":[{"id":"120100000000001"},{"id":"120100000000002"}]}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}))
	id, err := c.findCampaignByName(context.Background(), "act_1", "My Campaign", "OUTCOME_TRAFFIC")
	if err == nil {
		t.Fatal("findCampaignByName error = nil, want non-nil error for multiple matches")
	}
	if id != "" {
		t.Errorf("id = %q, want empty string on error", id)
	}
	if !strings.Contains(err.Error(), "matched 2 existing campaigns") {
		t.Errorf("error message = %q, want 'matched 2 existing campaigns'", err.Error())
	}
	if !strings.Contains(err.Error(), "cannot disambiguate") {
		t.Errorf("error message = %q, want 'cannot disambiguate'", err.Error())
	}
}

// TestCreateCampaignWithoutReconcileByNameDoesNotLookUpOrReuse pins the gate on the
// by-name reconciliation. It is opt-in for two reasons, and this test binds both:
//
//   - buildCampaignName is event/region/objective/project — NOT brief-unique. Two briefs
//     for the same event and objective under the same project produce the same name, and
//     an unconditional lookup would attach both to one upstream campaign.
//   - DELETE frees the (brief, platform) slot LOCALLY and never touches the ad platform
//     (docs/api-catalog.md), so the documented delete -> re-dispatch flow — the supported
//     way to fix a campaign created with the wrong budget — meets a same-named campaign
//     still living upstream. Budget is not a name segment, so reuse would silently re-run
//     the OLD budget and report success.
//
// With the flag unset the client must issue NO filtering GET and must POST a new campaign,
// even though the server here would happily return a name match.
func TestCreateCampaignWithoutReconcileByNameDoesNotLookUpOrReuse(t *testing.T) {
	var mu sync.Mutex
	lookupCount := 0
	campaignPostCount := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"id":"120100000000012"}`
		switch {
		case req.Method == http.MethodGet && strings.Contains(req.URL.RawQuery, "filtering"):
			mu.Lock()
			lookupCount++
			mu.Unlock()
			// A name match IS available upstream. The gate, not the absence of a match,
			// must be what stops the reuse.
			body = `{"data":[{"id":"120200000000123","status":"PAUSED","objective":"OUTCOME_TRAFFIC"}]}`
		case req.Method == http.MethodGet:
			body = `{"name":"x"}`
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/campaigns"):
			mu.Lock()
			campaignPostCount++
			mu.Unlock()
			body = `{"id":"120100000000099"}`
		case strings.HasSuffix(req.URL.Path, "/adsets"):
			body = `{"id":"120200000000001"}`
		case strings.HasSuffix(req.URL.Path, "/adcreatives"):
			body = `{"id":"creative_1"}`
		case strings.HasSuffix(req.URL.Path, "/ads"):
			body = `{"id":"ad_1"}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
		// ReconcileByName deliberately unset — this is the default every caller uses today.
	})
	if err != nil {
		t.Fatalf("CreateCampaign error: %v", err)
	}
	mu.Lock()
	lookups, posts := lookupCount, campaignPostCount
	mu.Unlock()
	if lookups != 0 {
		t.Errorf("by-name lookup issued %d times with ReconcileByName unset, want 0", lookups)
	}
	if posts != 1 {
		t.Errorf("campaign POST called %d times, want 1 (a fresh campaign, not a reuse)", posts)
	}
	if res.CampaignID != "120100000000099" {
		t.Errorf("campaign id = %q, want the newly created 120100000000099 (not the same-named 120200000000123)", res.CampaignID)
	}
	if anyStepContains(res.Steps, "already exists by name") {
		t.Errorf("no reuse step may appear when ReconcileByName is unset, got %v", res.Steps)
	}
}

// TestCreateCampaignNonNumericCreatedIDIsUnconfirmed pins the interpolation gate on the
// ids this client CREATES, not just the ones it looks up. A freshly created id is the only
// one that reaches CampaignResult ungated: it is persisted and spliced into
// "/{campaignID}/..." paths on every later call (status toggle, metrics, ad set lookup),
// each of which would reject it far from where the campaign was made. A malformed 2xx is a
// malformed SUCCESS — the campaign exists, it just is not addressable — so the result must
// stay a name-carrying UNCONFIRMED partial, never a clean failure that lets a retry create
// a duplicate paid campaign.
func TestCreateCampaignNonNumericCreatedIDIsUnconfirmed(t *testing.T) {
	for _, bad := range []string{"123?fields=x", "123/../../me", "12 3", "abc"} {
		t.Run(bad, func(t *testing.T) {
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := `{"name":"x"}`
				if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/campaigns") {
					b, _ := json.Marshal(map[string]string{"id": bad})
					body = string(b)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}, nil
			})
			c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
				WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}), WithClock(fixedMetaClock()))
			res, err := c.CreateCampaign(context.Background(), CampaignInput{
				EventName:       "E",
				Project:         "tlf",
				RegistrationURL: "https://x.example.org/e",
				GeoTargets:      []string{"US"},
				Budget:          10,
				StartDate:       "2026-08-01",
				EndDate:         "2026-08-31",
				Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
			})
			if err == nil {
				t.Fatal("expected an error for a 2xx carrying a non-numeric campaign id")
			}
			if res == nil || res.CampaignName == "" {
				t.Fatalf("expected a partial result carrying the campaign name so the orphan stays reconcilable, got %+v", res)
			}
			if res.CampaignID != "" {
				t.Errorf("the unusable id must not be published as CampaignID, got %q", res.CampaignID)
			}
			// Same classification as the existing no-id branch: a non-nil partial is what
			// makes the dispatcher report UNCONFIRMED and KEEP the claim (internal/dispatch
			// gates on result == nil), so the pair is not freed for a duplicating retry.
			if !anyStepContains(res.Steps, "verify by name in Meta Ads Manager") {
				t.Errorf("expected a step telling the operator to reconcile by name, got %v", res.Steps)
			}
		})
	}
}

// TestCreateCampaignNonNumericAdSetIDIsUnconfirmed is the ad-set half of the same gate.
// The partial result must still carry the created campaign id (a real orphan the caller
// can address) while withholding the unusable ad set id.
func TestCreateCampaignNonNumericAdSetIDIsUnconfirmed(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"name":"x"}`
		switch {
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/campaigns"):
			body = `{"id":"120100000000099"}`
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/adsets"):
			body = `{"id":"120200000000001?fields=x"}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL("http://meta.test"), WithHTTPClient(&http.Client{Transport: rt}), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
	})
	if err == nil {
		t.Fatal("expected an error for a 2xx carrying a non-numeric ad set id")
	}
	if res == nil || res.CampaignID != "120100000000099" {
		t.Fatalf("the partial must carry the created campaign id so the orphan is addressable, got %+v", res)
	}
	if res.AdSetID != "" {
		t.Errorf("the unusable ad set id must not be published as AdSetID, got %q", res.AdSetID)
	}
	if res.AdSetName == "" {
		t.Error("the partial must carry the ad set NAME so the ad set stays reconcilable")
	}
	if !strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("a malformed 2xx must be worded UNCONFIRMED (the ad set may exist), got %v", err)
	}
}

// TestDoCreateTruncatedGraphThrottleStaysAmbiguous covers the intersection of two paths that
// each work on their own: a create (which never retries a throttle) whose throttled response
// body fails to read.
//
// Meta reports rate limiting as an HTTP 400 carrying a Graph rate-limit code far more often
// than as a 429, and `createOutcomeAmbiguous` recognises the shed by that CODE — a bare 400
// is an ordinary semantic rejection. A truncated read does not mean the envelope was
// unusable: the common shape is a complete JSON body followed by a connection closed early on
// a mismatched Content-Length, so the code is right there in the bytes we did get. Dropping it
// from the returned *APIError leaves 400/code 0, which classifies as a CLEAN failure — the
// dispatcher then releases the claim and the next attempt re-POSTs a create Meta may already
// have committed, duplicating a PAID campaign.
//
// The 429 subtest is the control: it stays ambiguous on the status alone, so a regression that
// only drops the Graph code fails the 400 case and not this one, which is what localises it.
func TestDoCreateTruncatedGraphThrottleStaysAmbiguous(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		// wantCode is the Graph code the *APIError must carry out of the truncated read; 0
		// means the response had no envelope to preserve.
		wantCode int
	}{
		{
			name:     "HTTP 400 with a Graph rate-limit envelope",
			status:   http.StatusBadRequest,
			body:     `{"error":{"message":"User request limit reached","type":"OAuthException","code":17,"fbtrace_id":"AbC"}}`,
			wantCode: 17,
		},
		{
			name:     "HTTP 429 with no envelope",
			status:   http.StatusTooManyRequests,
			body:     `{"error":`,
			wantCode: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				// Advertise more than we send, then hijack and close: the body that DID
				// arrive is complete JSON, but the read fails.
				w.Header().Set("Content-Length", "100000")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
					}
				}
			}))
			defer srv.Close()

			c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1"},
				WithBaseURL(srv.URL), withRetryBaseDelay(time.Millisecond))
			var out createResponse
			err := c.doCreate(context.Background(), "/x", map[string]any{"a": 1}, &out)
			if err == nil {
				t.Fatal("expected an error, got nil — a truncated body is never a successful create")
			}

			var ae *APIError
			if !errors.As(err, &ae) {
				t.Fatalf("want *APIError, got %T: %v", err, err)
			}
			if ae.StatusCode != tc.status {
				t.Errorf("APIError.StatusCode = %d, want %d", ae.StatusCode, tc.status)
			}
			if ae.Code != tc.wantCode {
				t.Errorf("APIError.Code = %d, want %d — the Graph code parsed from the bytes that "+
					"DID arrive must survive the read failure; it is what identifies the shed",
					ae.Code, tc.wantCode)
			}
			if !createOutcomeAmbiguous(err) {
				t.Errorf("createOutcomeAmbiguous = false for a throttled create with an unreadable "+
					"body; Meta may have committed the node before shedding, so classifying this as "+
					"a clean failure invites a duplicate paid campaign (err: %v)", err)
			}
		})
	}
}

// TestRedactSecretsRemovesTheConfiguredTokenVerbatim pins the half that shape-based
// redaction cannot cover.
//
// credentialRE's Bearer alternative matches [A-Za-z0-9._~+/=-]. Credentials.AccessToken
// is trimmed and otherwise accepted as given, and Meta's own app access tokens are
// "{app-id}|{app-secret}" — '|' is not in that alphabet. Shape-based redaction alone
// therefore stops at the pipe and emits "Bearer [REDACTED]|<app-secret>": the secret
// half survives, wearing a redaction marker. Replacing the CONFIGURED token by exact
// value cannot be defeated by a character nobody anticipated.
func TestRedactSecretsRemovesTheConfiguredTokenVerbatim(t *testing.T) {
	const appSecret = "9f3c1ab77e2d4c5ePUNCT"
	const token = "1234567890|" + appSecret

	c := NewClient(Credentials{AccessToken: token}, AccountConfig{AccountID: "act_777"}, WithBaseURL("https://example.invalid"))

	cases := []struct {
		name string
		in   string
	}{
		{"reflected authorization header", "403 blocked by proxy\nAuthorization: Bearer " + token},
		{"bare token in an html error page", "<h1>Bad Request</h1><pre>token=" + token + "</pre>"},
		{"token with no surrounding context", token},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := c.redactSecrets(tc.in)
			if strings.Contains(got, appSecret) {
				t.Errorf("app-secret half of the token survived redaction: %q", got)
			}
			if strings.Contains(got, token) {
				t.Errorf("configured token survived redaction: %q", got)
			}
			if !strings.Contains(got, "[REDACTED]") {
				t.Errorf("redaction marker missing, snippet may have been dropped instead: %q", got)
			}
		})
	}

	// A short configured secret is NOT substring-replaced: at that length it matches
	// ordinary prose and would shred the diagnostic without protecting anything.
	// The shape-based pass still runs, so a bearer-shaped occurrence is still caught.
	short := NewClient(Credentials{AccessToken: "ab"}, AccountConfig{AccountID: "act_777"}, WithBaseURL("https://example.invalid"))
	if got := short.redactSecrets("unable to reach ab.example.com"); got != "unable to reach ab.example.com" {
		t.Errorf("short secret was substring-replaced, destroying the snippet: %q", got)
	}
}

// TestCreateCampaignLookupStatusConflictIsCleanFailure and its objective sibling pin the
// OTHER half of the "every failed lookup is UNCONFIRMED" rule: a definite conflict is not
// a failed lookup. findCampaignByName enumerated the name successfully and READ the
// match's status, so the name is known to be occupied by a campaign this create cannot
// adopt. Absence is not unconfirmed — presence is confirmed, with a stated reason.
//
// Classifying it UNCONFIRMED would be worse than noisy. The dispatcher would retain a
// partial and send an operator to Ads Manager to verify a fact the error already states,
// and every retry would repeat it, because the conflict is stable: the name stays taken
// until someone renames or deletes the live campaign.
func TestCreateCampaignLookupStatusConflictIsCleanFailure(t *testing.T) {
	res, err := runConflictLookup(t, `{"data":[{"id":"120200000000123","status":"ACTIVE","objective":"OUTCOME_TRAFFIC"}]}`)
	assertCleanConflict(t, res, err, "status")
}

func TestCreateCampaignLookupObjectiveConflictIsCleanFailure(t *testing.T) {
	res, err := runConflictLookup(t, `{"data":[{"id":"120200000000123","status":"PAUSED","objective":"OUTCOME_LEADS"}]}`)
	assertCleanConflict(t, res, err, "objective")
}

func runConflictLookup(t *testing.T, lookupBody string) (*CampaignResult, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			_, _ = io.WriteString(w, lookupBody)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
		default:
			t.Errorf("a definite name conflict must not reach a mutating call, got %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	return c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", Objective: "traffic",
		RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
		Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
		ReconcileByName: true,
	})
}

func assertCleanConflict(t *testing.T, res *CampaignResult, err error, kind string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error for a %s conflict on the name lookup", kind)
	}
	if !errors.Is(err, errLookupConflict) {
		t.Errorf("error does not carry errLookupConflict, so the definite/ambiguous split is not expressible by callers: %v", err)
	}
	if createOutcomeAmbiguous(err) {
		t.Errorf("a %s conflict is reported UNCONFIRMED; the lookup completed and read the match, so the name is KNOWN to be taken — an operator would be sent to verify what the error already says, on every retry, forever: %v", kind, err)
	}
	if res != nil {
		t.Errorf("a clean failure returned a partial result (%+v); nothing was created, so there is nothing to reconcile", res)
	}
}

// TestCreateCampaignAdSetLookupFailureIsUnconfirmed covers the ad-set half of the same
// rule, which an earlier revision left on the opposite side of it: it reported a
// pre-send/4xx ad-set lookup failure as a clean failure because "the ad set was
// definitely not looked up". True, and beside the point. This lookup runs only when the
// campaign was ADOPTED from a prior attempt, so a prior attempt may well have parented an
// ad set under it; a lookup that never left the process establishes that no better than a
// timeout does. Reported as failed, the next dispatch POSTs the same deterministic ad-set
// name under the same campaign and duplicates real spend.
func TestCreateCampaignAdSetLookupFailureIsUnconfirmed(t *testing.T) {
	for _, tc := range []struct{ name, kind string }{{"4xx", "4xx"}, {"cancelled context", "cancel"}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering") &&
					strings.HasSuffix(r.URL.Path, "/campaigns"):
					// An adoptable campaign: this is what makes the ad-set lookup run at all.
					_, _ = io.WriteString(w, `{"data":[{"id":"120200000000123","status":"PAUSED","objective":"OUTCOME_TRAFFIC"}]}`)
				case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering") &&
					strings.HasSuffix(r.URL.Path, "/adsets"):
					if tc.kind == "cancel" {
						cancel()
					}
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":{"message":"bad filter","type":"OAuthException","code":100}}`)
				case r.Method == http.MethodGet:
					_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
				default:
					t.Errorf("a failed ad-set lookup must not reach a mutating call, got %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
			res, err := c.CreateCampaign(ctx, CampaignInput{
				EventName: "E", Project: "tlf", Objective: "traffic",
				RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
				Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
				Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
				ReconcileByName: true,
			})
			if err == nil {
				t.Fatal("expected an error for a failed ad set name lookup")
			}
			if res == nil {
				t.Fatal("the ad-set lookup failure returned (nil, err), discarding the adopted campaign id and the ad-set name a retry needs to reconcile against")
			}
			if !strings.Contains(err.Error(), "UNCONFIRMED") {
				t.Errorf("error = %q, want it marked UNCONFIRMED", err)
			}
			if !createOutcomeAmbiguous(err) {
				t.Error("createOutcomeAmbiguous is false, so the dispatcher records a clean failure and the next dispatch duplicates the ad set")
			}
		})
	}
}

// TestCreateCampaignAdSetLookupConflictIsCleanFailure pins the AD-SET half of the
// definite/ambiguous split. The campaign half had two tests; this half had none, and the
// arm it covers was returning a partial result while its own comment, and
// docs/knowledge/code/internal-platform-meta.md, both called it a clean failure.
//
// The partial is what made it wrong. The dispatcher releases the retained claim only when
// the result is nil (internal/dispatch/meta.go at the CreateCampaign call) and treats every
// non-nil result as UNCONFIRMED, so a stable non-PAUSED ad set was reported as "verify in
// Ads Manager" on every retry forever — the exact loop errLookupConflict exists to break.
//
// Reaching this arm requires the campaign lookup to SUCCEED with an adoptable (PAUSED,
// matching-objective) match, because the ad-set lookup is gated on existingCampaignID != "".
// That gate is also why dropping the partial costs nothing: the campaign it described was
// found by name, not created by this call.
func TestCreateCampaignAdSetLookupConflictIsCleanFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/adsets"):
			// The ad set exists under the adopted campaign and is ACTIVE: name taken.
			_, _ = io.WriteString(w, `{"data":[{"id":"120200000000999","status":"ACTIVE"}]}`)
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			// Campaign lookup: an adoptable match, so the ad-set lookup is reached.
			_, _ = io.WriteString(w, `{"data":[{"id":"120200000000123","status":"PAUSED","objective":"OUTCOME_TRAFFIC"}]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"x","currency":"USD"}`)
		default:
			t.Errorf("a definite ad-set name conflict must not reach a mutating call, got %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100}, WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName: "E", Project: "tlf", Objective: "traffic",
		RegistrationURL: "https://x.example.org/e", GeoTargets: []string{"US"},
		Budget: 10, StartDate: "2026-08-01", EndDate: "2026-08-31",
		Variants:        []AdVariant{{PrimaryText: "p", Headline: "h"}},
		ReconcileByName: true,
	})
	assertCleanConflict(t, res, err, "ad set status")
}

// A 5xx on the /adimages upload must NOT be reported as "the ad/creative may have been
// created". At that point only the image upload has run: no adcreative and no ad request has
// been attempted, so nothing exists to verify in Ads Manager. The generic UNCONFIRMED wording
// sends an operator to look for an object that certainly does not exist AND tells them not to
// recreate it — which on this path is the one instruction that guarantees the variant never
// runs. The upload itself is content-addressed, so REPEATING THE UPLOAD re-derives the same
// hash; only the library image may or may not have landed, and that is harmless. That is a
// property of repeating the upload, not a recovery promise: a normal re-dispatch reuses the
// terminal created_degraded campaign and never reaches /adimages again, which
// TestAmbiguousUploadStepDoesNotPromiseRedispatchRecovery pins directly.
func TestCreateCampaignUploadStageFailureDoesNotClaimTheAdMayExist(t *testing.T) {
	// Counted with atomics, not plain ints: httptest.Server runs each handler in its own
	// goroutine and the assertions below read from the test goroutine, so a plain int is an
	// unsynchronised handoff. `make test` runs -race always (Makefile:95), which makes that a
	// detected failure rather than a theoretical one — and it would surface as an unrelated
	// test flaking on a loaded runner. See
	// docs/reviews/knowledge-base/test-hygiene.md:httptest-handler-state-needs-synchronized-handoff.
	var uploadHits, creativeHits, adHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/adimages"):
			atomic.AddInt32(&uploadHits, 1)
			// A 5xx is ambiguous for a MUTATING call in general, which is exactly why the
			// upload arm reaches createOutcomeAmbiguous today.
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"upstream unavailable","type":"OAuthException","code":2}}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			atomic.AddInt32(&creativeHits, 1)
			_, _ = io.WriteString(w, `{"id":"120300000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			atomic.AddInt32(&adHits, 1)
			_, _ = io.WriteString(w, `{"id":"120400000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			_, _ = io.WriteString(w, `{"id":"120200000000001"}`)
		case r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "filtering"):
			_, _ = io.WriteString(w, `{"data":[]}`)
		default:
			_, _ = io.WriteString(w, `{"name":"x"}`)
		}
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "E",
		Project:         "tlf",
		RegistrationURL: "https://x.example.org/e",
		GeoTargets:      []string{"US"},
		Budget:          10,
		StartDate:       "2026-08-01",
		EndDate:         "2026-08-31",
		Variants: []AdVariant{{
			PrimaryText: "p", Headline: "h",
			ImageBytes: []byte("\xff\xd8\xffnot-a-real-jpeg-but-bytes-are-bytes"),
			ImageMIME:  "image/jpeg",
		}},
	})
	if err != nil {
		t.Fatalf("a per-variant upload failure must stay non-fatal: %v", err)
	}
	if res == nil {
		t.Fatal("expected a campaign result")
	}

	// The premise of the assertion: the run really did stop at the upload.
	if atomic.LoadInt32(&uploadHits) == 0 {
		t.Fatalf("the upload was never attempted; this test cannot say anything about upload-stage classification")
	}
	if gotCreative, gotAd := atomic.LoadInt32(&creativeHits), atomic.LoadInt32(&adHits); gotCreative != 0 || gotAd != 0 {
		t.Fatalf("creative/ad requests were made (%d/%d); the failure did not stop at the upload stage",
			gotCreative, gotAd)
	}
	if res.AdCount != 0 {
		t.Errorf("ad count = %d, want 0", res.AdCount)
	}

	step := strings.Join(res.Steps, " | ")
	if strings.Contains(step, "it may have been created") {
		t.Errorf("an upload-stage failure was reported as though the AD may exist. No creative "+
			"or ad request was ever sent, so there is nothing to verify in Ads Manager, and "+
			"\"verify before recreating\" stops the variant from ever running.\nsteps: %s", step)
	}
	if !strings.Contains(step, "image upload") && !strings.Contains(step, "Image upload") {
		t.Errorf("the step does not tell the operator the failure was in the IMAGE UPLOAD stage; "+
			"they cannot act on it.\nsteps: %s", step)
	}
}

// The /adimages request is MULTIPART and its first part is the caller's image, so a proxy or
// gateway that reflects the request puts image bytes inside the first 300 characters of the
// response body — ahead of anything resembling Graph JSON. redactSecrets removes the Bearer
// token and known credentials and cannot recognise image bytes, so surfacing a redacted
// snippet here (as do() does for ordinary JSON calls) copies binary creative content into
// APIError.Message, which CreateCampaign writes into CampaignResult.Steps and persists.
//
// This asserts the bytes do not reach the error at all, rather than asserting some particular
// redaction: there is no rule that can reliably tell image bytes from an error message, so
// withholding the body is the only answer that holds for every image.
func TestUploadImageErrorNeverCarriesTheRequestBody(t *testing.T) {
	marker := "IMAGEBYTESMARKER0123456789"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write(body) // a proxy reflecting the request back
	}))
	defer srv.Close()

	c := NewClient(Credentials{AccessToken: "tok-value-long-enough"}, AccountConfig{AccountID: "act_1", PageID: "100", CurrencyOffset: 100},
		WithBaseURL(srv.URL), WithClock(fixedMetaClock()))
	_, err := c.uploadImage(context.Background(), []byte(marker+strings.Repeat("A", 500)), "image/jpeg")
	if err == nil {
		t.Fatal("expected an error from a 502 upload")
	}
	if strings.Contains(err.Error(), marker) {
		t.Errorf("the caller's image bytes reached the error, which is persisted into "+
			"CampaignResult.Steps: %v", err)
	}
	if strings.Contains(err.Error(), "Content-Disposition") {
		t.Errorf("the reflected multipart request body reached the error: %v", err)
	}
	// The failure must still be classifiable as ambiguous: withholding the body removes the
	// DETAIL, and must not silently convert an unknown outcome into a clean rejection.
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected an *APIError, got %T", err)
	}
	if !apiErr.EnvelopeUnreadable {
		t.Error("a non-Graph error body must be marked EnvelopeUnreadable; a missing Code would " +
			"otherwise read as a clean semantic rejection")
	}
}
