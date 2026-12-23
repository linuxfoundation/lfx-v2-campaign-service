// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// audienceCountServer answers every request with status and body and records the raw query.
func audienceCountServer(t *testing.T, status int, body string, gotQuery *atomic.Value) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("method %s, want GET", r.Method)
		}
		if r.URL.Path != "/audienceCounts" {
			t.Errorf("path %s, want /audienceCounts", r.URL.Path)
		}
		if v := r.Header.Get("X-Restli-Protocol-Version"); v != "2.0.0" {
			t.Errorf("X-Restli-Protocol-Version %q, want 2.0.0", v)
		}
		if gotQuery != nil {
			gotQuery.Store(r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// The request LinkedIn documents (Audience Counts, encoded sample request), for its own sample
// targeting: one location clause and one skills clause.
func TestAudienceCount_DocumentedRequestShape(t *testing.T) {
	var gotQuery atomic.Value
	srv, calls := audienceCountServer(t, http.StatusOK, `{"elements":[{"active":0,"total":25312600}],"paging":{"count":10,"links":[],"start":0}}`, &gotQuery)
	c := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv.URL))

	criteria, err := ForecastTargetingCriteria(&Targeting{Include: []map[string][]string{{"skills": {"urn:li:skill:17"}}}},
		[]string{"urn:li:geo:102221843"}, nil, "")
	if err != nil {
		t.Fatalf("ForecastTargetingCriteria: %v", err)
	}
	got, err := c.AudienceCount(context.Background(), criteria)
	if err != nil {
		t.Fatalf("AudienceCount: %v", err)
	}
	if got != (AudienceCount{Total: 25312600}) {
		t.Errorf("count = %+v, want Total 25312600", got)
	}
	// LinkedIn's sample, plus the en_US interface locale clause every create's audience carries.
	want := "q=targetingCriteriaV2&targetingCriteria=(include:(and:List((or:(urn%3Ali%3AadTargetingFacet%3Alocations:List(urn%3Ali%3Ageo%3A102221843))),(or:(urn%3Ali%3AadTargetingFacet%3Askills:List(urn%3Ali%3Askill%3A17))),(or:(urn%3Ali%3AadTargetingFacet%3AinterfaceLocales:List(urn%3Ali%3Alocale%3Aen_US))))))"
	if raw, _ := gotQuery.Load().(string); raw != want {
		t.Errorf("query string\n got %s\nwant %s", raw, want)
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1", calls.Load())
	}
}

// The criteria are the create's: the location facet asked for, the caller's exclusions, and the
// configured employer exclusions merged into exclude.employers. A staffCountRange value's
// parentheses and comma are encoded, as in LinkedIn's Ad Budget Pricing encoded sample.
func TestForecastTargetingCriteria_RendersTheCreateCriteria(t *testing.T) {
	tg := &Targeting{
		Include: []map[string][]string{{"staffCountRanges": {"urn:li:staffCountRange:(501,1000)"}}},
		Exclude: map[string][]string{"skills": {"urn:li:skill:9"}},
	}
	criteria, err := ForecastTargetingCriteria(tg, []string{"urn:li:geo:1", "urn:li:geo:2"}, []string{"urn:li:organization:5"}, FacetProfileLocations)
	if err != nil {
		t.Fatalf("ForecastTargetingCriteria: %v", err)
	}
	got, err := restliValue(criteria)
	if err != nil {
		t.Fatalf("restliValue: %v", err)
	}
	want := "(exclude:(or:(urn%3Ali%3AadTargetingFacet%3Aemployers:List(urn%3Ali%3Aorganization%3A5),urn%3Ali%3AadTargetingFacet%3Askills:List(urn%3Ali%3Askill%3A9)))," +
		"include:(and:List((or:(urn%3Ali%3AadTargetingFacet%3AprofileLocations:List(urn%3Ali%3Ageo%3A1,urn%3Ali%3Ageo%3A2))),(or:(urn%3Ali%3AadTargetingFacet%3AstaffCountRanges:List(urn%3Ali%3AstaffCountRange%3A%28501%2C1000%29))),(or:(urn%3Ali%3AadTargetingFacet%3AinterfaceLocales:List(urn%3Ali%3Alocale%3Aen_US))))))"
	if got != want {
		t.Errorf("criteria\n got %s\nwant %s", got, want)
	}
}

// A caller that names interfaceLocales gets exactly its own, and the caller's targeting is not
// modified when the en_US clause is added.
func TestForecastTargetingCriteria_InterfaceLocale(t *testing.T) {
	own := &Targeting{Include: []map[string][]string{{"skills": {"urn:li:skill:1"}, FacetInterfaceLocales: {"urn:li:locale:de_DE"}}}}
	criteria, err := ForecastTargetingCriteria(own, []string{"urn:li:geo:1"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := restliValue(criteria)
	if strings.Contains(got, "en_US") || !strings.Contains(got, "de_DE") {
		t.Errorf("criteria %s: want only the caller's locale", got)
	}
	plain := &Targeting{Include: []map[string][]string{{"skills": {"urn:li:skill:1"}}}}
	if _, err := ForecastTargetingCriteria(plain, []string{"urn:li:geo:1"}, nil, ""); err != nil {
		t.Fatal(err)
	}
	if len(plain.Include) != 1 {
		t.Errorf("the caller's include was modified: %v", plain.Include)
	}
}

func TestForecastTargetingCriteria_RequiresTargeting(t *testing.T) {
	if _, err := ForecastTargetingCriteria(nil, []string{"urn:li:geo:1"}, nil, ""); !errors.Is(err, ErrAudienceForecastInvalid) {
		t.Errorf("nil targeting err = %v, want ErrAudienceForecastInvalid", err)
	}
}

func TestRestliValue_RefusesUnknownShapes(t *testing.T) {
	if _, err := restliValue(map[string]any{"x": 1}); err == nil {
		t.Error("an int value rendered; want an error")
	}
}

// LinkedIn answers total 0 below 300 members: that is BelowMinimum, never a plain zero count.
func TestParseAudienceCount(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		want    AudienceCount
		wantErr bool
	}{
		{name: "documented sample", body: `{"elements":[{"active":0,"total":25312600}]}`, want: AudienceCount{Total: 25312600}},
		{name: "under 300 answers zero", body: `{"elements":[{"active":0,"total":0}]}`, want: AudienceCount{BelowMinimum: true}},
		{name: "whole double", body: `{"elements":[{"total":41000.0}]}`, want: AudienceCount{Total: 41000}},
		{name: "no elements field", body: `{}`, wantErr: true},
		{name: "empty elements", body: `{"elements":[]}`, wantErr: true},
		{name: "total absent", body: `{"elements":[{"active":5}]}`, wantErr: true},
		{name: "total null", body: `{"elements":[{"total":null}]}`, wantErr: true},
		{name: "total negative", body: `{"elements":[{"total":-1}]}`, wantErr: true},
		{name: "total fraction", body: `{"elements":[{"total":12.5}]}`, wantErr: true},
		{name: "total string", body: `{"elements":[{"total":"300"}]}`, wantErr: true},
		{name: "not json", body: `<html>`, wantErr: true},
		{name: "repeated total", body: `{"elements":[{"total":48000,"total":0}]}`, wantErr: true},
		{name: "repeated total differing in case", body: `{"elements":[{"total":48000,"Total":0}]}`, wantErr: true},
		{name: "repeated elements", body: `{"elements":[{"total":48000}],"elements":[{"total":0}]}`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseAudienceCount([]byte(tc.body))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("got %+v, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A 429 is not retried: the forecast is sent once and fails fast.
func TestAudienceCount_SendsOnce(t *testing.T) {
	srv, calls := audienceCountServer(t, http.StatusTooManyRequests, `{"message":"throttled"}`, nil)
	c := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv.URL))
	criteria, err := ForecastTargetingCriteria(&Targeting{Include: []map[string][]string{{"skills": {"urn:li:skill:17"}}}}, []string{"urn:li:geo:1"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.AudienceCount(context.Background(), criteria); err == nil {
		t.Fatal("a 429 succeeded; want an error")
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1 (no retry)", calls.Load())
	}
}

func TestValidateForecastGeoURNs(t *testing.T) {
	got, err := ValidateForecastGeoURNs([]string{"urn:li:geo:2", "urn:li:geo:1", "urn:li:geo:2"})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if strings.Join(got, ",") != "urn:li:geo:2,urn:li:geo:1" {
		t.Errorf("got %v, want repeats dropped in order", got)
	}
	for _, bad := range [][]string{nil, {}, {"urn:li:country:us"}, {"urn:li:geo:1", ""}} {
		if _, err := ValidateForecastGeoURNs(bad); !errors.Is(err, ErrAudienceForecastInvalid) {
			t.Errorf("%q: err = %v, want ErrAudienceForecastInvalid", bad, err)
		}
	}
	many := make([]string, MaxForecastGeoTargets+1)
	for i := range many {
		many[i] = "urn:li:geo:" + strconv.Itoa(i+1)
	}
	if _, err := ValidateForecastGeoURNs(many); !errors.Is(err, ErrAudienceForecastInvalid) {
		t.Errorf("%d geos: err = %v, want ErrAudienceForecastInvalid", len(many), err)
	}
}
