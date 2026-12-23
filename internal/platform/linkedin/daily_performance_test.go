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

// dailyElement is one DAILY element for campaign 777 on the given day.
func dailyElement(day int, extra string) string {
	return fmt.Sprintf(`{"pivotValues":["urn:li:sponsoredCampaign:777"],"dateRange":{"start":{"year":2026,"month":11,"day":%d},"end":{"year":2026,"month":11,"day":%d}}%s}`, day, day, extra)
}

// #984: one pivot=CAMPAIGN, timeGranularity=DAILY request for the window, filtered by the account
// and the campaign, projecting dateRange; rows are per day, oldest first, with the monitor's rules.
func TestCampaignDailyPerformance_RequestAndRows(t *testing.T) {
	srv, urls := creativePerfServer(t, http.StatusOK, `{"elements":[`+
		dailyElement(3, `,"impressions":500,"clicks":5,"costInLocalCurrency":"12.50","externalWebsiteConversions":2,"oneClickLeads":3`)+`,`+
		dailyElement(1, `,"impressions":900,"clicks":30,"costInLocalCurrency":null`)+
		`],"paging":{"count":10,"start":0,"links":[]}}`)
	start, end := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)
	perf, err := creativePerfClient(srv.URL).CampaignDailyPerformance(context.Background(), "512345678", "777", start, end)
	if err != nil {
		t.Fatalf("CampaignDailyPerformance: %v", err)
	}
	got := urls()
	if len(got) != 1 {
		t.Fatalf("requests = %d, want exactly 1", len(got))
	}
	for _, want := range []string{
		"/adAnalytics?q=analytics&pivot=CAMPAIGN&timeGranularity=DAILY",
		"dateRange=(start:(day:1,month:11,year:2026),end:(day:7,month:11,year:2026))",
		"campaigns=List(urn%3Ali%3AsponsoredCampaign%3A777)",
		"accounts=List(urn%3Ali%3AsponsoredAccount%3A512345678)",
		"fields=" + monitorAnalyticsFields + ",dateRange",
	} {
		if !strings.Contains(got[0], want) {
			t.Errorf("request %s\nlacks %s", got[0], want)
		}
	}
	if !perf.WindowStart.Equal(start) || !perf.WindowEnd.Equal(end) || len(perf.Days) != 2 {
		t.Fatalf("perf = %+v", perf)
	}
	d1, d3 := perf.Days[0], perf.Days[1]
	if !d1.Date.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) || !d1.SpendUnmeasured || d1.Impressions != 900 {
		t.Errorf("day 1 = %+v, want 2026-11-01, 900 impressions, unmeasured spend", d1)
	}
	if !d3.Date.Equal(time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)) || d3.Spend != 12.5 || d3.Conversions == nil || *d3.Conversions != 2 || d3.Leads == nil || *d3.Leads != 3 {
		t.Errorf("day 3 = %+v, want 2026-11-03, spend 12.5, 2 conversions, 3 leads", d3)
	}
}

// An answer that could be partial or ambiguous is refused, never reported in part: a next page,
// another campaign, a day outside the window, a multi-day, missing or impossible dateRange, a
// repeated day, a repeated key, a null or negative count, clicks without impressions, or more than
// one pivot value.
func TestCampaignDailyPerformance_RefusesUntrustedAnswers(t *testing.T) {
	for name, body := range map[string]string{
		"next page":                  `{"elements":[` + dailyElement(1, "") + `],"paging":{"links":[{"rel":"next","href":"/x"}]}}`,
		"another campaign":           `{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:778"],"dateRange":{"start":{"year":2026,"month":11,"day":1},"end":{"year":2026,"month":11,"day":1}}}]}`,
		"outside window":             `{"elements":[` + dailyElement(9, "") + `]}`,
		"multi-day element":          `{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:777"],"dateRange":{"start":{"year":2026,"month":11,"day":1},"end":{"year":2026,"month":11,"day":2}}}]}`,
		"no dateRange":               `{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:777"]}]}`,
		"not a calendar day":         `{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:777"],"dateRange":{"start":{"year":2026,"month":11,"day":31},"end":{"year":2026,"month":11,"day":31}}}]}`,
		"repeated day":               `{"elements":[` + dailyElement(2, "") + `,` + dailyElement(2, "") + `]}`,
		"repeated key":               `{"elements":[` + dailyElement(2, "") + `],"elements":[]}`,
		"negative impressions":       `{"elements":[` + dailyElement(2, `,"impressions":-1,"clicks":0`) + `]}`,
		"negative clicks":            `{"elements":[` + dailyElement(2, `,"impressions":10,"clicks":-1`) + `]}`,
		"clicks without impressions": `{"elements":[` + dailyElement(2, `,"impressions":0,"clicks":3`) + `]}`,
		"two pivot values":           `{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:777","urn:li:sponsoredCampaign:777"],"dateRange":{"start":{"year":2026,"month":11,"day":2},"end":{"year":2026,"month":11,"day":2}}}]}`,
		"null impressions":           `{"elements":[` + dailyElement(2, `,"impressions":null`) + `]}`,
	} {
		srv, _ := creativePerfServer(t, http.StatusOK, body)
		_, err := creativePerfClient(srv.URL).CampaignDailyPerformance(context.Background(), "512345678", "777",
			time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC))
		if !errors.Is(err, ErrDailyPerformanceUntrusted) {
			t.Errorf("%s: err = %v, want ErrDailyPerformanceUntrusted", name, err)
		}
	}
}

// Ids and the range are checked before any request.
func TestCampaignDailyPerformance_ValidatesBeforeTheRequest(t *testing.T) {
	srv, urls := creativePerfServer(t, http.StatusOK, `{"elements":[]}`)
	c := creativePerfClient(srv.URL)
	day := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		account, campaign string
		start, end        time.Time
	}{
		{"abc", "777", day, day.AddDate(0, 0, 6)},
		{"512345678", "07", day, day.AddDate(0, 0, 6)},
		{"512345678", "777", day, day},
		{"512345678", "777", day.AddDate(0, 0, 6), day},
	} {
		if _, err := c.CampaignDailyPerformance(context.Background(), tc.account, tc.campaign, tc.start, tc.end); err == nil {
			t.Errorf("%+v: want an error", tc)
		}
	}
	if n := len(urls()); n != 0 {
		t.Errorf("requests = %d, want 0", n)
	}
}

// A response with 15,000 elements may have been cut off by LinkedIn's ceiling (no paging), so it is
// refused even when every element is a distinct, valid day.
func TestCampaignDailyPerformance_RefusesTheElementCeiling(t *testing.T) {
	first := time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)
	many := make([]string, dailyPerformanceMaxElements)
	for i := range many {
		d := first.AddDate(0, 0, i)
		many[i] = fmt.Sprintf(`{"pivotValues":["urn:li:sponsoredCampaign:777"],"dateRange":{"start":{"year":%d,"month":%d,"day":%d},"end":{"year":%d,"month":%d,"day":%d}}}`,
			d.Year(), d.Month(), d.Day(), d.Year(), d.Month(), d.Day())
	}
	srv, _ := creativePerfServer(t, http.StatusOK, `{"elements":[`+strings.Join(many, ",")+`]}`)
	_, err := creativePerfClient(srv.URL).CampaignDailyPerformance(context.Background(), "512345678", "777", first, first.AddDate(0, 0, dailyPerformanceMaxElements))
	if !errors.Is(err, ErrDailyPerformanceUntrusted) || !strings.Contains(err.Error(), "ceiling") {
		t.Errorf("err = %v, want the element-ceiling refusal", err)
	}
}
