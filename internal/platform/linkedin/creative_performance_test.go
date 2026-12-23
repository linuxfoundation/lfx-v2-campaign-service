// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// creativePerfServer answers every request with body and records the request URLs.
func creativePerfServer(t *testing.T, status int, body string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var urls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		urls = append(urls, r.URL.String())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), urls...)
	}
}

func creativePerfClient(srvURL string) *Client {
	now := time.Date(2026, 12, 19, 15, 4, 5, 0, time.UTC)
	return NewClient(Credentials{AccessToken: "tok-secret-abc"}, RuntimeConfig{},
		WithBaseURL(srvURL), WithClock(func() time.Time { return now }))
}

// #917: one pivot=CREATIVE request filtered by the account and the campaign, over the monitor's
// trailing-days window, projecting the monitor's field set; rows carry the monitor's rules (an
// absent metric is nil, a negative count nil, an unparseable spend unmeasured) and are ordered by
// spend, impressions, then id.
func TestCampaignCreativePerformance_RequestAndRows(t *testing.T) {
	srv, urls := creativePerfServer(t, http.StatusOK, `{"elements":[`+
		`{"pivotValues":["urn:li:sponsoredCreative:30"],"impressions":500,"clicks":5,"costInLocalCurrency":"12.50","externalWebsiteConversions":2,"oneClickLeads":3,"oneClickLeadFormOpens":9},`+
		`{"pivotValues":["urn:li:sponsoredCreative:10"],"impressions":900,"clicks":30,"costInLocalCurrency":"40.00"},`+
		`{"pivotValues":["urn:li:sponsoredCreative:20"],"impressions":700,"clicks":7,"costInLocalCurrency":"not-a-number","oneClickLeads":-1}`+
		`],"paging":{"count":10,"start":0,"links":[]}}`)
	perf, err := creativePerfClient(srv.URL).CampaignCreativePerformance(context.Background(), "512345678", "777", 30)
	if err != nil {
		t.Fatalf("CampaignCreativePerformance: %v", err)
	}
	got := urls()
	if len(got) != 1 {
		t.Fatalf("requests = %d, want exactly 1", len(got))
	}
	for _, want := range []string{
		"/adAnalytics?q=analytics&pivot=CREATIVE&timeGranularity=ALL",
		"dateRange=(start:(day:20,month:11,year:2026),end:(day:19,month:12,year:2026))",
		"campaigns=List(urn%3Ali%3AsponsoredCampaign%3A777)",
		"accounts=List(urn%3Ali%3AsponsoredAccount%3A512345678)",
		"fields=" + monitorAnalyticsFields,
	} {
		if !strings.Contains(got[0], want) {
			t.Errorf("request %s\nlacks %s", got[0], want)
		}
	}
	if !perf.WindowStart.Equal(time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)) || !perf.WindowEnd.Equal(time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("window = %v..%v, want 2026-11-20..2026-12-19", perf.WindowStart, perf.WindowEnd)
	}
	if len(perf.Creatives) != 3 {
		t.Fatalf("creatives = %d, want 3", len(perf.Creatives))
	}
	ids := []string{perf.Creatives[0].CreativeID, perf.Creatives[1].CreativeID, perf.Creatives[2].CreativeID}
	if strings.Join(ids, ",") != "10,30,20" {
		t.Errorf("order = %v, want 10,30,20 (spend desc; the unmeasured spend last)", ids)
	}
	c10, c30, c20 := perf.Creatives[0], perf.Creatives[1], perf.Creatives[2]
	if c10.Spend != 40 || c10.Conversions != nil || c10.Leads != nil || c10.LeadFormOpens != nil || c10.SpendUnmeasured {
		t.Errorf("creative 10 = %+v, want spend 40 and nil metrics", c10)
	}
	if c30.Spend != 12.5 || c30.Conversions == nil || *c30.Conversions != 2 || c30.Leads == nil || *c30.Leads != 3 || c30.LeadFormOpens == nil || *c30.LeadFormOpens != 9 {
		t.Errorf("creative 30 = %+v, want spend 12.5, 2 conversions, 3 leads, 9 opens", c30)
	}
	if !c20.SpendUnmeasured || c20.Spend != 0 || c20.Leads != nil || c20.Impressions != 700 {
		t.Errorf("creative 20 = %+v, want unmeasured spend, nil leads (negative), 700 impressions", c20)
	}
}

// An empty elements array is LinkedIn's authoritative "no creative delivered": an empty list, not
// an error.
func TestCampaignCreativePerformance_EmptyIsEmpty(t *testing.T) {
	srv, _ := creativePerfServer(t, http.StatusOK, `{"elements":[]}`)
	perf, err := creativePerfClient(srv.URL).CampaignCreativePerformance(context.Background(), "512345678", "777", 7)
	if err != nil || perf == nil || len(perf.Creatives) != 0 {
		t.Fatalf("got %+v, %v; want an empty list and no error", perf, err)
	}
}

// Every answer that could let a partial or ambiguous list read as whole is refused.
func TestCampaignCreativePerformance_RefusesUntrustedAnswers(t *testing.T) {
	for name, body := range map[string]string{
		"repeated key":                `{"elements":[{"pivotValues":["urn:li:sponsoredCreative:1"],"impressions":1,"impressions":2}]}`,
		"next page":                   `{"elements":[],"paging":{"links":[{"rel":"next","href":"/x"}]}}`,
		"campaign urn":                `{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:1"],"impressions":1}]}`,
		"non-numeric id":              `{"elements":[{"pivotValues":["urn:li:sponsoredCreative:abc"],"impressions":1}]}`,
		"malformed paging":            `{"elements":[],"paging":{"links":{"rel":"next"}}}`,
		"element ceiling":             manyCreatives(creativePerformanceMaxElements),
		"null paging link":            `{"elements":[],"paging":{"links":[null]}}`,
		"link without rel":            `{"elements":[],"paging":{"links":[{"href":"/x"}]}}`,
		"link with null rel":          `{"elements":[],"paging":{"links":[{"rel":null,"href":"/x"}]}}`,
		"negative impressions":        `{"elements":[{"pivotValues":["urn:li:sponsoredCreative:1"],"impressions":-1}]}`,
		"negative clicks":             `{"elements":[{"pivotValues":["urn:li:sponsoredCreative:1"],"impressions":3,"clicks":-1}]}`,
		"clicks, no impressions":      `{"elements":[{"pivotValues":["urn:li:sponsoredCreative:1"],"clicks":5}]}`,
		"null impressions":            `{"elements":[{"pivotValues":["urn:li:sponsoredCreative:1"],"impressions":null}]}`,
		"null clicks":                 `{"elements":[{"pivotValues":["urn:li:sponsoredCreative:1"],"impressions":100,"clicks":null}]}`,
		"null Clicks, case-folded":    `{"elements":[{"pivotValues":["urn:li:sponsoredCreative:1"],"impressions":100,"Clicks":null}]}`,
		"null clicks, unicode-folded": `{"elements":[{"pivotValues":["urn:li:sponsoredCreative:1"],"impressions":100,"click\u017f":null}]}`,
		"two pivot values":            `{"elements":[{"pivotValues":["urn:li:sponsoredCreative:1","urn:li:sponsoredCreative:2"],"impressions":1}]}`,
		"duplicate creative":          `{"elements":[{"pivotValues":["urn:li:sponsoredCreative:1"]},{"pivotValues":["urn:li:sponsoredCreative:1"]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := creativePerfServer(t, http.StatusOK, body)
			_, err := creativePerfClient(srv.URL).CampaignCreativePerformance(context.Background(), "512345678", "777", 7)
			if !errors.Is(err, ErrCreativePerformanceUntrusted) {
				t.Fatalf("err = %v, want ErrCreativePerformanceUntrusted", err)
			}
		})
	}
	for name, body := range map[string]string{
		"no elements": `{}`,
		"no pivot":    `{"elements":[{"impressions":1}]}`,
		"not json":    `<html>`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := creativePerfServer(t, http.StatusOK, body)
			if _, err := creativePerfClient(srv.URL).CampaignCreativePerformance(context.Background(), "512345678", "777", 7); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

// Ids are validated before anything is sent; an upstream error carries no body text.
func TestCampaignCreativePerformance_ValidationAndUpstreamError(t *testing.T) {
	srv, urls := creativePerfServer(t, http.StatusInternalServerError, `{"message":"secret upstream text"}`)
	c := creativePerfClient(srv.URL)
	for _, tc := range []struct{ account, campaign string }{{"abc", "777"}, {"512345678", "07"}, {"512345678", ""}} {
		if _, err := c.CampaignCreativePerformance(context.Background(), tc.account, tc.campaign, 7); err == nil {
			t.Errorf("account %q campaign %q: want a validation error", tc.account, tc.campaign)
		}
	}
	if _, err := c.CampaignCreativePerformance(context.Background(), "512345678", "777", 0); err == nil {
		t.Error("days 0: want an error")
	}
	if n := len(urls()); n != 0 {
		t.Fatalf("requests before validation passed = %d, want 0", n)
	}
	_, err := c.CampaignCreativePerformance(context.Background(), "512345678", "777", 7)
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusInternalServerError {
		t.Fatalf("err = %v, want an apiError 500", err)
	}
	if strings.Contains(err.Error(), "secret upstream text") {
		t.Errorf("error %q quotes the upstream body", err)
	}
}

// manyCreatives is an analytics body with n distinct creatives.
func manyCreatives(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf(`{"pivotValues":["urn:li:sponsoredCreative:%d"]}`, i+1)
	}
	return `{"elements":[` + strings.Join(parts, ",") + `]}`
}

// An explicit null spend is unmeasured, not a measured 0; an omitted one is the monitor's 0.
func TestCampaignCreativePerformance_NullSpendIsUnmeasured(t *testing.T) {
	srv, _ := creativePerfServer(t, http.StatusOK, `{"elements":[`+
		`{"pivotValues":["urn:li:sponsoredCreative:1"],"impressions":5,"costInLocalCurrency":null},`+
		`{"pivotValues":["urn:li:sponsoredCreative:2"],"impressions":4}]}`)
	perf, err := creativePerfClient(srv.URL).CampaignCreativePerformance(context.Background(), "512345678", "777", 7)
	if err != nil {
		t.Fatalf("CampaignCreativePerformance: %v", err)
	}
	byID := map[string]CreativePerformanceRow{}
	for _, c := range perf.Creatives {
		byID[c.CreativeID] = c
	}
	if !byID["1"].SpendUnmeasured {
		t.Errorf("creative 1 (null spend) = %+v, want unmeasured", byID["1"])
	}
	if byID["2"].SpendUnmeasured || byID["2"].Spend != 0 {
		t.Errorf("creative 2 (omitted spend) = %+v, want a measured 0", byID["2"])
	}
}

// #984: the Range reads ask LinkedIn for exactly the caller's UTC days, whatever the clock says,
// and report that window; a start after the end is refused before any request.
func TestCampaignPerformanceRange_AsksForTheGivenDays(t *testing.T) {
	start := time.Date(2026, 9, 3, 18, 0, 0, 0, time.UTC)
	end := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	wantRange := "dateRange=(start:(day:3,month:9,year:2026),end:(day:1,month:10,year:2026))"
	srv, urls := creativePerfServer(t, http.StatusOK, `{"elements":[]}`)
	c := creativePerfClient(srv.URL)
	creatives, err := c.CampaignCreativePerformanceRange(context.Background(), "512345678", "777", start, end)
	if err != nil {
		t.Fatalf("CampaignCreativePerformanceRange: %v", err)
	}
	conversions, err := c.CampaignConversionPerformanceRange(context.Background(), "512345678", "777", start, end)
	if err != nil {
		t.Fatalf("CampaignConversionPerformanceRange: %v", err)
	}
	got := urls()
	if len(got) != 2 {
		t.Fatalf("requests = %d, want 2", len(got))
	}
	for i, pivot := range []string{"pivot=CREATIVE", "pivot=CONVERSION"} {
		if !strings.Contains(got[i], wantRange) || !strings.Contains(got[i], pivot) || !strings.Contains(got[i], "timeGranularity=ALL") {
			t.Errorf("request %d %s\nwant %s and %s", i, got[i], pivot, wantRange)
		}
	}
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	for name, w := range map[string][2]time.Time{
		"creative":   {creatives.WindowStart, creatives.WindowEnd},
		"conversion": {conversions.WindowStart, conversions.WindowEnd},
	} {
		if !w[0].Equal(day(2026, 9, 3)) || !w[1].Equal(day(2026, 10, 1)) {
			t.Errorf("%s window = %v..%v, want 2026-09-03..2026-10-01", name, w[0], w[1])
		}
	}

	if _, err := c.CampaignCreativePerformanceRange(context.Background(), "512345678", "777", end, start); err == nil {
		t.Error("creative: a start after the end was not refused")
	}
	if _, err := c.CampaignConversionPerformanceRange(context.Background(), "512345678", "777", end, start); err == nil {
		t.Error("conversion: a start after the end was not refused")
	}
	if _, err := c.CampaignCreativePerformanceRange(context.Background(), "512345678", "777", end, end); err == nil {
		t.Error("creative: a one-day range (end not after start) was not refused")
	}
	if n := len(urls()); n != 2 {
		t.Errorf("requests after the refusals = %d, want still 2", n)
	}
}
