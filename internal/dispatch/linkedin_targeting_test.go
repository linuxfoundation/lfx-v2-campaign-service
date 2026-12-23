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
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// TestLinkedIn_TargetingPreflightRefusesWrongTypedEmployerExclusions pins that, with targeting
// set, a malformed employerExclusions is the synchronous 400, not a job that fails later.
func TestLinkedIn_TargetingPreflightRefusesWrongTypedEmployerExclusions(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, excl := range []string{`[17]`, `"urn:li:company:1"`, `[null]`, `["urn:li:company:1",null]`} {
		cfg := json.RawMessage(`{"linkedInConfig":{"employerExclusions":` + excl + `,"targeting":{"include":[{"skills":["urn:li:skill:1"]}]}}}`)
		err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, cfg)
		if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), "employerExclusions must be an array") {
			t.Errorf("employerExclusions %s: PreflightCreate = %v, want the 400", excl, err)
		}
	}
	// Without targeting the profile path is unchanged: not this check's business.
	cfg := json.RawMessage(`{"linkedInConfig":{"employerExclusions":[17]}}`)
	if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, cfg); !errors.Is(err, domain.ErrPreflightNotApplicable) {
		t.Errorf("without targeting: PreflightCreate = %v, want not applicable", err)
	}
}

// linkedInTargetingConfig is a create config with linkedInConfig.targeting and NO targeting
// profiles: with targeting set the profile is not read, so none is needed.
func linkedInTargetingConfig(targeting string) json.RawMessage {
	return json.RawMessage(`{"linkedInConfig":{
		"budgetUsd":100,"startDate":"2099-01-01","endDate":"2099-02-01",
		"geoTargets":[{"label":"United States","urn":"urn:li:geo:103644278"}],
		"targetingProfile":"cloud-native",
		"employerExclusions":["urn:li:company:1111"],
		"variants":[{"introText":"Join us — it's great and long enough","headline":"KubeCon 2099"}],
		"targeting":` + targeting + `
	}}`)
}

const validLinkedInTargeting = `{"include":[{"titles":["urn:li:title:1234","urn:li:title:1234"]},{"dynamicSegments":["urn:li:adSegment:16182906"]}],
	"exclude":{"audienceMatchingSegments":["urn:li:adSegment:11462646"]}}`

func TestLinkedIn_TargetingRefusedWhileTheFlagIsOff(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
	cfg := linkedInTargetingConfig(validLinkedInTargeting)

	err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, cfg)
	if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), constants.EnvLinkedInAdsTargetingEnabled) {
		t.Fatalf("PreflightCreate = %v, want a 400 naming %s", err, constants.EnvLinkedInAdsTargetingEnabled)
	}
	_, err = d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg)
	var nuc interface{ NoUpstreamCreate() bool }
	if !errors.Is(err, domain.ErrCreateConfigInvalid) || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
		t.Fatalf("Dispatch = %v, want a not-created config refusal", err)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d LinkedIn requests for a refused create", n)
	}
}

// TestLinkedIn_DispatchRefusesMisspelledTargetingKey drives Dispatch itself, the async path's
// second line of defence after a job exists (#557 review): with the flag on, a misspelled
// "excldue" decodes leniently into a Targeting with no exclude, passes linkedinTargeting, and
// would reach the upstream create with a wider audience than asked unless Dispatch runs
// checkTargetingShape too. PreflightCreate's copy of the check is pinned by
// TestLinkedIn_TargetingPreflight.
func TestLinkedIn_DispatchRefusesMisspelledTargetingKey(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
	cfg := linkedInTargetingConfig(`{"include":[{"skills":["urn:li:skill:1"]}],"excldue":{"seniorities":["urn:li:seniority:1"]}}`)

	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg)
	var nuc interface{ NoUpstreamCreate() bool }
	if !errors.Is(err, domain.ErrCreateConfigInvalid) || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
		t.Fatalf("Dispatch = %v, want a not-created config refusal", err)
	}
	if !strings.Contains(err.Error(), "linkedInConfig.targeting must be an object") {
		t.Errorf("Dispatch = %v, want the targeting shape refusal", err)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d LinkedIn requests for a refused create", n)
	}
}

func TestLinkedIn_TargetingPreflight(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct {
		name, targeting, want string
	}{
		{"valid", validLinkedInTargeting, ""},
		{"titles with seniorities", `{"include":[{"titles":["urn:li:title:1"]},{"seniorities":["urn:li:seniority:5"]}]}`, "titles together"},
		{"unknown facet", `{"include":[{"firstDegreeConnectionCompanies":["urn:li:organization:2"]}]}`, "unknown facet"},
		{"no clauses", `{"include":[]}`, "at least one clause"},
		{"exclude as an array", `{"include":[{"skills":["urn:li:skill:1"]}],"exclude":[]}`, "must be an object"},
		{"exclude as a string", `{"include":[{"skills":["urn:li:skill:1"]}],"exclude":"x"}`, "must be an object"},
		{"include as an object", `{"include":{"skills":["urn:li:skill:1"]}}`, "must be an object"},
		{"a number facet value", `{"include":[{"skills":[1]}]}`, "must be an object"},
		{"null", `null`, "must be an object"},
		{"misspelled exclude", `{"include":[{"skills":["urn:li:skill:1"]}],"excldue":{"seniorities":["urn:li:seniority:1"]}}`, "must be an object"},
		{"included employer in employerExclusions", `{"include":[{"employers":["urn:li:organization:1111"]}]}`, "is in employerExclusions"},
		{"locale excluded", `{"include":[{"skills":["urn:li:skill:1"]}],"exclude":{"interfaceLocales":["urn:li:locale:en_US"]}}`, "only under include"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, linkedInTargetingConfig(tc.targeting))
			if tc.want == "" {
				if !errors.Is(err, domain.ErrPreflightNotApplicable) {
					t.Fatalf("PreflightCreate = %v, want not applicable", err)
				}
				return
			}
			msg, pre := domain.AsPreflightRefusal(err)
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !pre || !strings.Contains(msg, "linkedInConfig.targeting") || !strings.Contains(msg, tc.want) {
				t.Fatalf("PreflightCreate = %v, want a pre-flight 400 containing %q", err, tc.want)
			}
		})
	}
}

// TestLinkedIn_TargetingReachesTheCampaign pins the dispatcher wiring: the validated targeting
// reaches the campaign's targetingCriteria (with the config's employer exclusions merged), no
// targeting profile is required, and the stored snapshot carries it.
func TestLinkedIn_TargetingReachesTheCampaign(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	var mu sync.Mutex
	var criteria json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`)
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "adCampaignGroups"):
			_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCampaignGroup:100"}`)
		case strings.Contains(r.URL.Path, "adCampaigns"):
			var body struct {
				TargetingCriteria json.RawMessage `json:"targetingCriteria"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			criteria = body.TargetingCriteria
			w.Header().Set("x-restli-id", "urn:li:sponsoredCampaign:200")
			_, _ = io.WriteString(w, `{}`)
		case strings.Contains(r.URL.Path, "posts"):
			_, _ = io.WriteString(w, `{"id":"urn:li:share:300"}`)
		case strings.Contains(r.URL.Path, "creatives"):
			_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCreative:400"}`)
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	clock := func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(srv.URL), linkedin.WithClock(clock))

	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, linkedInTargetingConfig(validLinkedInTargeting))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	want := `{"exclude":{"or":{"urn:li:adTargetingFacet:audienceMatchingSegments":["urn:li:adSegment:11462646"],` +
		`"urn:li:adTargetingFacet:employers":["urn:li:company:1111"]}},` +
		`"include":{"and":[{"or":{"urn:li:adTargetingFacet:locations":["urn:li:geo:103644278"]}},` +
		`{"or":{"urn:li:adTargetingFacet:titles":["urn:li:title:1234"]}},` +
		`{"or":{"urn:li:adTargetingFacet:dynamicSegments":["urn:li:adSegment:16182906"]}}]}}`
	mu.Lock()
	got := string(criteria)
	mu.Unlock()
	if got != want {
		t.Errorf("targetingCriteria:\n got %s\nwant %s", got, want)
	}
	if !strings.Contains(string(camp.ConfigSnapshot), `"targeting"`) || !strings.Contains(string(camp.ConfigSnapshot), "urn:li:adSegment:16182906") {
		t.Errorf("snapshot lost the targeting: %s", camp.ConfigSnapshot)
	}
	// The snapshot stores the normalised copy Dispatch validated, duplicates dropped.
	if n := strings.Count(string(camp.ConfigSnapshot), "urn:li:title:1234"); n != 1 {
		t.Errorf("snapshot holds the title %d times, want the normalised copy (1): %s", n, camp.ConfigSnapshot)
	}
}

func TestLinkedIn_NoTargetingIsUnchangedByTheFlag(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "")
	d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
	cfg := json.RawMessage(`{"linkedInConfig":{"budgetUsd":100,"targetingProfile":"cloud-native"}}`)
	if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, cfg); !errors.Is(err, domain.ErrPreflightNotApplicable) {
		t.Fatalf("PreflightCreate = %v, want not applicable", err)
	}
}

// TestEveryLinkedInFacetIsClassifiedForTheMarketingOpsGate pins the agreement between the
// client's facet keys and the create path's role gate: exactly the ad-segment facets, included
// or excluded, are reported by service.LinkedInMarketingOpsInputs. A new facet that names an
// account resource must be added to both.
func TestEveryLinkedInFacetIsClassifiedForTheMarketingOpsGate(t *testing.T) {
	segment := map[string]bool{linkedin.FacetAudienceMatchingSegments: true, linkedin.FacetDynamicSegments: true}
	for _, key := range linkedin.TargetingFacetKeys() {
		for _, where := range []string{`{"include":[{"` + key + `":["v"]}]}`, `{"include":[{"skills":["v"]}],"exclude":{"` + key + `":["v"]}}`} {
			got := len(service.LinkedInMarketingOpsInputs(linkedInTargetingConfig(where))) > 0
			if got != segment[key] {
				t.Errorf("facet %s in %s: gated = %v, want %v", key, where, got, segment[key])
			}
		}
	}
}

// TestLinkedIn_ReusedCampaignTargetingStopIsNotReusable pins the #557 review fix end to end
// through Dispatch: when linkedInConfig.targeting is set and the client finds the campaign by
// name, it stops before any creative, and the row it returns is the retained partial orphan —
// 'pending' with the campaign id kept for repair — not created_degraded, which the orchestrator
// preserves and reuses as complete (TestOrchestrator_TargetingStopIsNotReusedOnRetry in the
// service package drives that half). The first run creates the campaign, so its targeting is
// written and it is a clean 'created'; the second finds that campaign by name.
func TestLinkedIn_ReusedCampaignTargetingStopIsNotReusable(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	li := &liWire{}
	cfg := linkedInTargetingConfig(validLinkedInTargeting)

	first, err := li.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg)
	if err != nil {
		t.Fatalf("first Dispatch: %v", err)
	}
	if first.Status != campaignStatusCreated || first.PlatformCampaignID == "" {
		t.Fatalf("first run: status %q id %q, want a created campaign", first.Status, first.PlatformCampaignID)
	}

	second, err := li.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg)
	if err == nil || !strings.Contains(err.Error(), "targeting NOT applied to reused campaign") {
		t.Fatalf("second Dispatch err = %v, want the reused-campaign stop", err)
	}
	var nuc interface{ NoUpstreamCreate() bool }
	if errors.As(err, &nuc) && nuc.NoUpstreamCreate() {
		t.Fatal("the stop must retain the claim (a campaign exists), not release it")
	}
	if second == nil {
		t.Fatal("the stop must return the row so the campaign id is recorded")
	}
	if second.Status != model.CampaignStatusPending {
		t.Errorf("stop status = %q, want %q (created_degraded would be reused as complete)", second.Status, model.CampaignStatusPending)
	}
	if second.PlatformCampaignID != first.PlatformCampaignID {
		t.Errorf("stop row campaign id = %q, want the reused %q kept for repair", second.PlatformCampaignID, first.PlatformCampaignID)
	}
	if !strings.Contains(string(second.Result), `"targetingNotApplied":true`) {
		t.Errorf("Result does not record the stop: %s", second.Result)
	}
	creates, creatives, _ := li.snapshot()
	if len(creates) != 1 || len(creatives) != 1 {
		t.Errorf("campaign creates %d, creatives %d; want 1 and 1 (the stop adds nothing)", len(creates), len(creatives))
	}
}
