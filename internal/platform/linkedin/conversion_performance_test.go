// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// #938: one pivot=CONVERSION request filtered by the account and the campaign, over the monitor's
// trailing-days window, projecting only the documented conversion fields; an omitted or null
// count is nil, a value is read from a string or a number, an unparseable value is nil, and rows
// are ordered by conversions (unreported last), value, then id.
func TestCampaignConversionPerformance_RequestAndRows(t *testing.T) {
	srv, urls := creativePerfServer(t, http.StatusOK, `{"elements":[`+
		`{"pivotValues":["urn:lla:llaPartnerConversion:30"],"externalWebsiteConversions":4,"externalWebsitePostClickConversions":3,"externalWebsitePostViewConversions":1,"conversionValueInLocalCurrency":"120.50"},`+
		`{"pivotValues":["urn:lla:llaPartnerConversion:10"],"externalWebsiteConversions":9,"conversionValueInLocalCurrency":45},`+
		`{"pivotValues":["urn:lla:llaPartnerConversion:20"],"externalWebsiteConversions":null,"conversionValueInLocalCurrency":"not-a-number"},`+
		`{"pivotValues":["urn:lla:llaPartnerConversion:40"],"externalWebsiteConversions":4.0,"conversionValueInLocalCurrency":null}`+
		`],"paging":{"count":10,"start":0,"links":[]}}`)
	perf, err := creativePerfClient(srv.URL).CampaignConversionPerformance(context.Background(), "512345678", "777", 30)
	if err != nil {
		t.Fatalf("CampaignConversionPerformance: %v", err)
	}
	got := urls()
	if len(got) != 1 {
		t.Fatalf("requests = %d, want exactly 1", len(got))
	}
	for _, want := range []string{
		"/adAnalytics?q=analytics&pivot=CONVERSION&timeGranularity=ALL",
		"dateRange=(start:(day:20,month:11,year:2026),end:(day:19,month:12,year:2026))",
		"campaigns=List(urn%3Ali%3AsponsoredCampaign%3A777)",
		"accounts=List(urn%3Ali%3AsponsoredAccount%3A512345678)",
		"&fields=externalWebsiteConversions,externalWebsitePostClickConversions,externalWebsitePostViewConversions,conversionValueInLocalCurrency,pivotValues",
	} {
		if !strings.Contains(got[0], want) {
			t.Errorf("request %s\nlacks %s", got[0], want)
		}
	}
	if !perf.WindowStart.Equal(time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)) || !perf.WindowEnd.Equal(time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("window = %v..%v, want 2026-11-20..2026-12-19", perf.WindowStart, perf.WindowEnd)
	}
	ids := make([]string, 0, len(perf.Rules))
	for _, r := range perf.Rules {
		ids = append(ids, r.RuleID)
	}
	if strings.Join(ids, ",") != "10,30,40,20" {
		t.Fatalf("order = %v, want 10,30,40,20 (conversions desc, value breaks the 4-4 tie, unreported last)", ids)
	}
	r10, r30, r40, r20 := perf.Rules[0], perf.Rules[1], perf.Rules[2], perf.Rules[3]
	if *r10.Conversions != 9 || r10.Value == nil || *r10.Value != 45 || r10.PostClickConversions != nil || r10.PostViewConversions != nil {
		t.Errorf("rule 10 = %+v, want 9 conversions, value 45 (a JSON number), nil post-click/post-view", r10)
	}
	if *r30.Conversions != 4 || *r30.PostClickConversions != 3 || *r30.PostViewConversions != 1 || *r30.Value != 120.5 {
		t.Errorf("rule 30 = %+v, want 4 (3 + 1), value 120.5", r30)
	}
	if r40.Conversions == nil || *r40.Conversions != 4 || r40.Value != nil {
		t.Errorf("rule 40 = %+v, want 4 conversions (4.0 is whole), nil value (null)", r40)
	}
	if r20.Conversions != nil || r20.Value != nil {
		t.Errorf("rule 20 = %+v, want nil conversions (null) and nil value (unparseable)", r20)
	}
}

// An empty elements array is LinkedIn's authoritative "no rule reported": an empty list.
func TestCampaignConversionPerformance_EmptyIsEmpty(t *testing.T) {
	srv, _ := creativePerfServer(t, http.StatusOK, `{"elements":[]}`)
	perf, err := creativePerfClient(srv.URL).CampaignConversionPerformance(context.Background(), "512345678", "777", 7)
	if err != nil || perf == nil || len(perf.Rules) != 0 {
		t.Fatalf("got %+v, %v; want an empty list and no error", perf, err)
	}
}

// Every answer that could let a partial, ambiguous or wrong list read as whole is refused.
func TestCampaignConversionPerformance_RefusesUntrustedAnswers(t *testing.T) {
	const rule = `"pivotValues":["urn:lla:llaPartnerConversion:1"]`
	for name, body := range map[string]string{
		"repeated key":          `{"elements":[{` + rule + `,"externalWebsiteConversions":1,"externalWebsiteConversions":2}]}`,
		"next page":             `{"elements":[],"paging":{"links":[{"rel":"next","href":"/x"}]}}`,
		"malformed paging":      `{"elements":[],"paging":{"links":{"rel":"next"}}}`,
		"null paging link":      `{"elements":[],"paging":{"links":[null]}}`,
		"element ceiling":       manyConversionRules(conversionPerformanceMaxElements),
		"creative urn":          `{"elements":[{"pivotValues":["urn:li:sponsoredCreative:1"],"externalWebsiteConversions":1}]}`,
		"non-numeric id":        `{"elements":[{"pivotValues":["urn:lla:llaPartnerConversion:abc"]}]}`,
		"zero id":               `{"elements":[{"pivotValues":["urn:lla:llaPartnerConversion:0"]}]}`,
		"no pivot":              `{"elements":[{"externalWebsiteConversions":1}]}`,
		"two pivot values":      `{"elements":[{"pivotValues":["urn:lla:llaPartnerConversion:1","urn:lla:llaPartnerConversion:2"]}]}`,
		"duplicate rule":        `{"elements":[{` + rule + `},{` + rule + `}]}`,
		"negative conversions":  `{"elements":[{` + rule + `,"externalWebsiteConversions":-1}]}`,
		"fractional post-click": `{"elements":[{` + rule + `,"externalWebsitePostClickConversions":1.5}]}`,
		"string post-view":      `{"elements":[{` + rule + `,"externalWebsitePostViewConversions":"3"}]}`,
		"exponent conversions":  `{"elements":[{` + rule + `,"externalWebsiteConversions":1e3}]}`,
		"case-folded repeat":    `{"elements":[{` + rule + `,"externalWebsiteConversions":1,"ExternalWebsiteConversions":5}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := creativePerfServer(t, http.StatusOK, body)
			_, err := creativePerfClient(srv.URL).CampaignConversionPerformance(context.Background(), "512345678", "777", 7)
			if !errors.Is(err, ErrConversionPerformanceUntrusted) {
				t.Fatalf("err = %v, want ErrConversionPerformanceUntrusted", err)
			}
		})
	}
	for name, body := range map[string]string{
		"no elements":   `{}`,
		"null elements": `{"elements":null}`,
		"not json":      `<html>`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := creativePerfServer(t, http.StatusOK, body)
			if _, err := creativePerfClient(srv.URL).CampaignConversionPerformance(context.Background(), "512345678", "777", 7); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

// Ids are validated before anything is sent; an upstream error carries no body text.
func TestCampaignConversionPerformance_ValidationAndUpstreamError(t *testing.T) {
	srv, urls := creativePerfServer(t, http.StatusInternalServerError, `{"message":"secret upstream text"}`)
	c := creativePerfClient(srv.URL)
	for _, tc := range []struct{ account, campaign string }{{"abc", "777"}, {"512345678", "07"}, {"512345678", ""}} {
		if _, err := c.CampaignConversionPerformance(context.Background(), tc.account, tc.campaign, 7); err == nil {
			t.Errorf("account %q campaign %q: want a validation error", tc.account, tc.campaign)
		}
	}
	if _, err := c.CampaignConversionPerformance(context.Background(), "512345678", "777", 0); err == nil {
		t.Error("days 0: want an error")
	}
	if n := len(urls()); n != 0 {
		t.Fatalf("requests before validation passed = %d, want 0", n)
	}
	_, err := c.CampaignConversionPerformance(context.Background(), "512345678", "777", 7)
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusInternalServerError {
		t.Fatalf("err = %v, want an apiError 500", err)
	}
	if strings.Contains(err.Error(), "secret upstream text") {
		t.Errorf("error %q quotes the upstream body", err)
	}
}

// manyConversionRules is an analytics body with n distinct conversion rules.
func manyConversionRules(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf(`{"pivotValues":["urn:lla:llaPartnerConversion:%d"]}`, i+1)
	}
	return `{"elements":[` + strings.Join(parts, ",") + `]}`
}
