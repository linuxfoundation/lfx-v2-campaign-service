// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

var _ service.LinkedInAudienceForecaster = (*LinkedInDispatcher)(nil)

func linkedInAudienceCountServer(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int32, *atomic.Value) {
	t.Helper()
	var calls atomic.Int32
	var lastQuery atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		lastQuery.Store(r.URL.RawQuery)
		if r.Method != http.MethodGet || r.URL.Path != "/audienceCounts" {
			t.Errorf("%s %s, want GET /audienceCounts", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls, &lastQuery
}

func forecastQuery() model.LinkedInAudienceForecastQuery {
	return model.LinkedInAudienceForecastQuery{
		GeoURNs:            []string{"urn:li:geo:103644278"},
		Include:            []map[string][]string{{"skills": {"urn:li:skill:17"}}},
		EmployerExclusions: []string{"urn:li:organization:1337"},
	}
}

func TestLinkedIn_ForecastAudienceSendsTheCreateCriteria(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	srv, calls, last := linkedInAudienceCountServer(t, http.StatusOK, `{"elements":[{"active":0,"total":48000}]}`)
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))

	res, called, err := d.ForecastLinkedInAudience(context.Background(), "cncf", model.ProviderLinkedInAds, forecastQuery())
	if err != nil || !called {
		t.Fatalf("ForecastLinkedInAudience = %v (called %v)", err, called)
	}
	if *res != (model.LinkedInAudienceForecast{AudienceCount: 48000}) {
		t.Errorf("res = %+v", *res)
	}
	q, _ := last.Load().(string)
	// The employer exclusion is merged into exclude.employers as the create merges it, the geo
	// clause comes first under the default locations facet, and the create's en_US interface
	// locale is added last, so the count is the created campaign's audience.
	for _, want := range []string{
		"q=targetingCriteriaV2",
		"exclude:(or:(urn%3Ali%3AadTargetingFacet%3Aemployers:List(urn%3Ali%3Aorganization%3A1337)))",
		"include:(and:List((or:(urn%3Ali%3AadTargetingFacet%3Alocations:List(urn%3Ali%3Ageo%3A103644278))),(or:(urn%3Ali%3AadTargetingFacet%3Askills:List(urn%3Ali%3Askill%3A17))),(or:(urn%3Ali%3AadTargetingFacet%3AinterfaceLocales:List(urn%3Ali%3Alocale%3Aen_US)))))",
	} {
		if !strings.Contains(q, want) {
			t.Errorf("query string %s\nmissing %s", q, want)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("requests = %d, want 1", calls.Load())
	}
}

func TestLinkedIn_ForecastAudienceUnderMinimum(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	srv, _, _ := linkedInAudienceCountServer(t, http.StatusOK, `{"elements":[{"active":0,"total":0}]}`)
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
	res, _, err := d.ForecastLinkedInAudience(context.Background(), "cncf", model.ProviderLinkedInAds, forecastQuery())
	if err != nil {
		t.Fatal(err)
	}
	if *res != (model.LinkedInAudienceForecast{BelowMinimum: true}) {
		t.Errorf("res = %+v, want BelowMinimum", *res)
	}
}

// Whatever the create's pre-flight refuses, the forecast refuses with the same sentence, before
// any request.
func TestLinkedIn_ForecastAudienceRefusesWhatTheCreateRefuses(t *testing.T) {
	srv, calls, _ := linkedInAudienceCountServer(t, http.StatusOK, `{"elements":[{"total":1000}]}`)
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))

	cases := []struct {
		name        string
		targetingOn bool
		mutate      func(*model.LinkedInAudienceForecastQuery)
	}{
		{name: "targeting gate off", mutate: func(*model.LinkedInAudienceForecastQuery) {}},
		{name: "no targeting", targetingOn: true, mutate: func(q *model.LinkedInAudienceForecastQuery) { q.Include = nil }},
		{name: "titles with seniorities", targetingOn: true, mutate: func(q *model.LinkedInAudienceForecastQuery) {
			q.Include = []map[string][]string{{"titles": {"urn:li:title:1"}}, {"seniorities": {"urn:li:seniority:5"}}}
		}},
		{name: "unknown facet", targetingOn: true, mutate: func(q *model.LinkedInAudienceForecastQuery) {
			q.Include = []map[string][]string{{"zodiac": {"urn:li:zodiac:1"}}}
		}},
		{name: "included employer in exclusions", targetingOn: true, mutate: func(q *model.LinkedInAudienceForecastQuery) {
			q.Include = []map[string][]string{{"employers": {"urn:li:organization:1337"}}}
		}},
		{name: "bad location facet", targetingOn: true, mutate: func(q *model.LinkedInAudienceForecastQuery) { q.LocationFacet = "ip" }},
		{name: "no geo", targetingOn: true, mutate: func(q *model.LinkedInAudienceForecastQuery) { q.GeoURNs = nil }},
		{name: "bad geo", targetingOn: true, mutate: func(q *model.LinkedInAudienceForecastQuery) { q.GeoURNs = []string{"urn:li:country:us"} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.targetingOn {
				t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
			} else {
				t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "")
			}
			q := forecastQuery()
			tc.mutate(&q)
			_, called, err := d.ForecastLinkedInAudience(context.Background(), "cncf", model.ProviderLinkedInAds, q)
			if _, ok := domain.AsPreflightRefusal(err); !ok || called {
				t.Fatalf("err = %v (called %v), want a pre-flight refusal before any request", err, called)
			}
			// The same targeting through the create's own pre-flight is refused with the same sentence.
			if len(q.Include) > 0 && tc.name != "bad location facet" && !strings.Contains(tc.name, "geo") {
				_, cerr := linkedinTargeting(linkedinConfig{
					Targeting:          &linkedin.Targeting{Include: q.Include, Exclude: q.Exclude},
					EmployerExclusions: q.EmployerExclusions,
				})
				if cerr == nil || cerr.Error() != err.Error() {
					t.Errorf("create refusal %v\nforecast refusal %v\nwant the same", cerr, err)
				}
			}
		})
	}
	if calls.Load() != 0 {
		t.Errorf("requests = %d, want 0", calls.Load())
	}
}

func TestLinkedIn_ForecastAudienceUpstreamFailure(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	srv, calls, _ := linkedInAudienceCountServer(t, http.StatusTooManyRequests, `{"message":"throttled"}`)
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
	_, called, err := d.ForecastLinkedInAudience(context.Background(), "cncf", model.ProviderLinkedInAds, forecastQuery())
	if err == nil || !called {
		t.Fatalf("err = %v (called %v), want an upstream error", err, called)
	}
	if _, ok := domain.AsPreflightRefusal(err); ok {
		t.Errorf("an upstream failure read as a pre-flight refusal: %v", err)
	}
	if calls.Load() != 1 {
		t.Errorf("requests = %d, want 1 (sent once)", calls.Load())
	}
	if errors.Is(err, linkedin.ErrAudienceForecastInvalid) {
		t.Errorf("upstream error carries the input sentinel: %v", err)
	}
}
