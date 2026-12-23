// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// dailyServer answers each GET with the next page and records its path and query.
func dailyServer(t *testing.T, pages ...string) (*Client, *[]*url.URL) {
	t.Helper()
	seen := &[]*url.URL{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := min(len(*seen), len(pages)-1)
		*seen = append(*seen, r.URL)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, pages[n])
	}))
	t.Cleanup(srv.Close)
	return newAudienceClient(srv), seen
}

func dailyRow(day string, impressions, clicks int, spend, extra string) string {
	return fmt.Sprintf(`{"campaign_id":"555","date_start":%q,"date_stop":%q,"account_currency":"EUR","impressions":"%d","clicks":"%d","spend":%q%s}`,
		day, day, impressions, clicks, spend, extra)
}

func dailyWindow() (time.Time, time.Time) {
	return time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
}

func TestCampaignDailyPerformance_ReadsEveryPageOldestFirst(t *testing.T) {
	c, seen := dailyServer(t,
		audiencePage("c1", dailyRow("2026-11-03", 400, 8, "9.50", "")),
		audiencePage("", dailyRow("2026-11-01", 100, 1, "2", "")))
	start, end := dailyWindow()
	got, err := c.CampaignDailyPerformance(context.Background(), "555", start, end, "")
	if err != nil {
		t.Fatalf("CampaignDailyPerformance: %v", err)
	}
	if len(*seen) != 2 {
		t.Fatalf("requests = %d, want 2", len(*seen))
	}
	q := (*seen)[0].Query()
	if !strings.HasSuffix((*seen)[0].Path, "/555/insights") || q.Get("time_range") != `{"since":"2026-11-01","until":"2026-11-30"}` ||
		q.Get("time_increment") != "1" || q.Get("level") != "campaign" || q.Get("fields") != "campaign_id,impressions,clicks,spend,account_currency" || q.Has("date_preset") {
		t.Errorf("request = %s?%v", (*seen)[0].Path, q)
	}
	if (*seen)[1].Query().Get("after") != "c1" {
		t.Errorf("second page cursor = %q", (*seen)[1].Query().Get("after"))
	}
	if got.Currency != "EUR" || len(got.Days) != 2 || got.Days[0].Date.Day() != 1 || got.Days[1].Date.Day() != 3 ||
		got.Days[1].Impressions != 400 || got.Days[1].Clicks != 8 || got.Days[1].CostMicros != 9_500_000 || got.Days[1].Conversions != nil {
		t.Errorf("result = %+v", got)
	}

	empty, _ := dailyServer(t, audiencePage(""))
	none, err := empty.CampaignDailyPerformance(context.Background(), "555", start, end, "")
	if err != nil || none.Days == nil || len(none.Days) != 0 || none.Currency != "" {
		t.Errorf("no delivery = %+v, %v; want an empty list and no currency", none, err)
	}
}

// A day with no entry for the action is a measured zero; a fractional count is not reported.
func TestCampaignDailyPerformance_CountsTheRequestedConversion(t *testing.T) {
	const lead = "offsite_conversion.fb_pixel_lead"
	action := func(v string) string {
		return fmt.Sprintf(`,"actions":[{"action_type":"link_click","value":"9"},{"action_type":%q,"value":%q}]`, lead, v)
	}
	c, seen := dailyServer(t, audiencePage("",
		dailyRow("2026-11-01", 10, 1, "1", action("3")),
		dailyRow("2026-11-02", 10, 1, "1", ""),
		dailyRow("2026-11-03", 10, 1, "1", action("0.5"))))
	start, end := dailyWindow()
	got, err := c.CampaignDailyPerformance(context.Background(), "555", start, end, lead)
	if err != nil {
		t.Fatalf("CampaignDailyPerformance: %v", err)
	}
	if f := (*seen)[0].Query().Get("fields"); !strings.HasSuffix(f, ",actions") {
		t.Errorf("fields = %q, want actions requested", f)
	}
	if n := got.Days[0].Conversions; n == nil || *n != 3 {
		t.Errorf("day 1 conversions = %v, want 3", n)
	}
	if n := got.Days[1].Conversions; n == nil || *n != 0 {
		t.Errorf("day 2 conversions = %v, want a measured 0", n)
	}
	if n := got.Days[2].Conversions; n != nil {
		t.Errorf("day 3 conversions = %d, want none for a fractional count", *n)
	}
}

func TestCampaignDailyPerformance_RefusesUntrustedAnswers(t *testing.T) {
	good := dailyRow("2026-11-01", 100, 1, "2", "")
	cases := map[string][]string{
		"no data field":       {`{}`},
		"a repeated key":      {`{"data":[` + good + `],"data":[]}`},
		"another campaign":    {audiencePage("", strings.Replace(good, `"555"`, `"556"`, 1))},
		"no campaign":         {audiencePage("", strings.Replace(good, `"campaign_id":"555",`, "", 1))},
		"more than one day":   {audiencePage("", strings.Replace(good, `"date_stop":"2026-11-01"`, `"date_stop":"2026-11-02"`, 1))},
		"not a day":           {audiencePage("", strings.ReplaceAll(good, "2026-11-01", "2026-11-31"))},
		"before the window":   {audiencePage("", dailyRow("2026-10-31", 1, 0, "0", ""))},
		"after the window":    {audiencePage("", dailyRow("2026-12-01", 1, 0, "0", ""))},
		"a repeated day":      {audiencePage("", good, good)},
		"null impressions":    {audiencePage("", strings.Replace(good, `"impressions":"100"`, `"impressions":null`, 1))},
		"negative clicks":     {audiencePage("", dailyRow("2026-11-01", 100, -1, "2", ""))},
		"unreadable spend":    {audiencePage("", dailyRow("2026-11-01", 100, 1, "2,00", ""))},
		"a bad currency":      {audiencePage("", strings.Replace(good, `"EUR"`, `"euro"`, 1))},
		"two currencies":      {audiencePage("", good, strings.Replace(dailyRow("2026-11-02", 1, 0, "0", ""), `"EUR"`, `"USD"`, 1))},
		"a repeated cursor":   {audiencePage("c1", good), audiencePage("c1")},
		"next without cursor": {`{"data":[` + good + `],"paging":{"next":"https://graph.facebook.com/x"}}`},
	}
	start, end := dailyWindow()
	for name, pages := range cases {
		t.Run(name, func(t *testing.T) {
			c, _ := dailyServer(t, pages...)
			got, err := c.CampaignDailyPerformance(context.Background(), "555", start, end, "")
			if err == nil || got != nil {
				t.Fatalf("got %+v, %v; want a refusal", got, err)
			}
		})
	}
}

func TestCampaignDailyPerformance_StopsAtThePageBound(t *testing.T) {
	pages := make([]string, 0, dailyPerformanceMaxPages+1)
	for i := range dailyPerformanceMaxPages + 1 {
		pages = append(pages, audiencePage(fmt.Sprintf("c%d", i), dailyRow(fmt.Sprintf("2026-11-%02d", i+1), 1, 0, "0", "")))
	}
	c, seen := dailyServer(t, pages...)
	start, end := dailyWindow()
	if got, err := c.CampaignDailyPerformance(context.Background(), "555", start, end, ""); err == nil || got != nil {
		t.Fatalf("got %+v, %v; want a refusal", got, err)
	}
	if len(*seen) != dailyPerformanceMaxPages {
		t.Errorf("requests = %d, want %d", len(*seen), dailyPerformanceMaxPages)
	}
}

func TestCampaignDailyPerformance_ValidatesBeforeTheRequest(t *testing.T) {
	c, seen := dailyServer(t, audiencePage(""))
	start, end := dailyWindow()
	for name, call := range map[string]func() error{
		"campaign id": func() error {
			_, err := c.CampaignDailyPerformance(context.Background(), "555/x", start, end, "")
			return err
		},
		"reversed window": func() error {
			_, err := c.CampaignDailyPerformance(context.Background(), "555", end, start, "")
			return err
		},
		"no window": func() error {
			_, err := c.CampaignDailyPerformance(context.Background(), "555", time.Time{}, end, "")
			return err
		},
	} {
		if call() == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if len(*seen) != 0 {
		t.Errorf("requests = %d, want none", len(*seen))
	}
}
