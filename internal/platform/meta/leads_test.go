// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const leadSecret = "person@example.com"

func leadJSON(id, ad, created string) string {
	return fmt.Sprintf(`{"id":%q,"created_time":%q,"ad_id":%q,"form_id":"66","field_data":[{"name":"email","values":[%q]}]}`, id, created, ad, leadSecret)
}

func leadAdJSON(id, campaign, account string) string {
	return fmt.Sprintf(`{"id":%q,"campaign_id":%q,"account_id":%q}`, id, campaign, account)
}

// leadServer answers GET <path> (or <path>?after=X, keyed "<path> X") and records every query.
func leadServer(t *testing.T, answers map[string]string) (*Client, func() []*http.Request) {
	t.Helper()
	var mu sync.Mutex
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r)
		mu.Unlock()
		key := r.URL.Path
		if a := r.URL.Query().Get("after"); a != "" {
			key += " " + a
		}
		body, ok := answers[key]
		if !ok || r.Method != http.MethodGet {
			t.Errorf("unexpected %s %s", r.Method, key)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL))
	return c, func() []*http.Request { mu.Lock(); defer mu.Unlock(); return append([]*http.Request(nil), seen...) }
}

func TestListCampaignLeads_ReadsEveryAdInTheRange(t *testing.T) {
	c, seen := leadServer(t, map[string]string{
		"/555/ads": `{"data":[` + leadAdJSON("901", "555", "777") + `,` + leadAdJSON("902", "555", "777") + `]}`,
		// The second row is before the range, as if Meta ignored the filter; the third repeats the first.
		"/901/leads": `{"data":[` + leadJSON("1", "901", "2026-12-02T10:00:00+0100") + `,` + leadJSON("2", "901", "2026-11-30T23:59:59+0000") +
			`],"paging":{"cursors":{"after":"P2"},"next":"https://graph.facebook.com/x?access_token=SECRET"}}`,
		"/901/leads P2": `{"data":[` + leadJSON("1", "901", "2026-12-02T10:00:00+0100") + `]}`,
		"/902/leads": `{"data":[{"id":"3","created_time":"2026-12-01T00:00:00+0000","field_data":[{"name":"q","values":["a","b"]},{"name":"none","values":[]}],` +
			`"custom_disclaimer_responses":[{"checkbox_key":"optional_1","is_checked":"1"},{"checkbox_key":"optional_2","is_checked":""}]}]}`,
	})
	from, to := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	got, err := c.ListCampaignLeads(context.Background(), "555", "act_777", LeadRange{From: from, To: to})
	want := []Lead{
		{ID: "1", CreatedAt: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC), AdID: "901", FormID: "66", Answers: []LeadAnswer{{"email", []string{leadSecret}}}},
		{ID: "3", CreatedAt: from, AdID: "902", Answers: []LeadAnswer{{"q", []string{"a", "b"}}, {"none", []string{}}},
			Consents: []LeadConsent{{"optional_1", true}, {"optional_2", false}}},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("leads = %+v, %v\nwant %+v", got, err, want)
	}
	reqs := seen() // the ads first, then their leads, several ads at once
	if q := reqs[0].URL.Query().Get("effective_status"); !strings.Contains(q, `"ARCHIVED"`) || strings.Contains(q, "DELETED") {
		t.Errorf("the ads are asked for with %s", q)
	}
	const filter = `[{"field":"time_created","operator":"GREATER_THAN_OR_EQUAL","value":1796083200},{"field":"time_created","operator":"LESS_THAN","value":1798761600}]`
	for _, r := range reqs[1:] {
		if r.URL.Query().Get("filtering") != filter {
			t.Errorf("%s filter = %s", r.URL.Path, r.URL.Query().Get("filtering"))
		}
	}
}

func TestListCampaignLeads_NoRangeSendsNoFilter(t *testing.T) {
	c, seen := leadServer(t, map[string]string{"/555/ads": `{"data":[` + leadAdJSON("901", "555", "777") + `]}`, "/901/leads": `{"data":[]}`})
	got, err := c.ListCampaignLeads(context.Background(), "555", "act_777", LeadRange{})
	if err != nil || got == nil || len(got) != 0 || seen()[1].URL.Query().Has("filtering") {
		t.Errorf("leads = %v, %v after %s", got, err, seen()[1].URL)
	}
}

// If Meta ignores the time filter, leads outside the range do not count towards the most one read returns.
func TestListCampaignLeads_OnlyLeadsInTheRangeCount(t *testing.T) {
	rows := make([]string, LeadsMax+50)
	for i := range rows {
		rows[i] = leadJSON(fmt.Sprint(i+1), "901", "2026-01-01T00:00:00+0000")
	}
	rows[7] = leadJSON("8", "901", "2026-12-02T10:00:00+0000")
	c, _ := leadServer(t, map[string]string{"/555/ads": `{"data":[` + leadAdJSON("901", "555", "777") + `]}`, "/901/leads": `{"data":[` + strings.Join(rows, ",") + `]}`})
	got, err := c.ListCampaignLeads(context.Background(), "555", "act_777", LeadRange{From: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)})
	if err != nil || len(got) != 1 || got[0].ID != "8" {
		t.Errorf("%d leads, %v", len(got), err)
	}
}

// Every refusal is the whole read's, and none of them holds what a person typed.
func TestListCampaignLeads_Refuses(t *testing.T) {
	own := `{"data":[` + leadAdJSON("901", "555", "777") + `]}`
	many := func(n int, row func(i int) string) string {
		rows := make([]string, n)
		for i := range rows {
			rows[i] = row(i + 1)
		}
		return `{"data":[` + strings.Join(rows, ",") + `],"paging":{"cursors":{"after":"%s"},"next":"x"}}`
	}
	lead := func(set string) map[string]string {
		return map[string]string{"/555/ads": own, "/901/leads": `{"data":[{"id":"1","created_time":"2026-12-02T10:00:00+0000",` + set + `}]}`}
	}
	full := many(LeadsMax+1, func(i int) string { return leadJSON(fmt.Sprint(i), "901", "2026-12-02T10:00:00+0000") })
	old := many(leadRowsMax+1, func(i int) string {
		return `{"id":"` + fmt.Sprint(i) + `","created_time":"2026-01-01T00:00:00+0000","field_data":[]}`
	})
	ads := many(leadAdPageSize, func(i int) string { return leadAdJSON(fmt.Sprint(i), "555", "777") })
	for name, tc := range map[string]struct {
		answers map[string]string
		want    error
		r       LeadRange
	}{
		"another campaign's ad": {map[string]string{"/555/ads": `{"data":[` + leadAdJSON("901", "556", "777") + `]}`}, nil, LeadRange{}},
		"another account's ad":  {map[string]string{"/555/ads": `{"data":[` + leadAdJSON("901", "555", "778") + `]}`}, ErrAdAccountMismatch, LeadRange{}},
		"another ad's lead":     {map[string]string{"/555/ads": own, "/901/leads": `{"data":[` + leadJSON("1", "902", "2026-12-02T10:00:00+0000") + `]}`}, nil, LeadRange{}},
		"no answers":            {lead(`"form_id":"66"`), nil, LeadRange{}},
		"an unreadable answer":  {lead(`"field_data":[{"name":"email","values":"` + leadSecret + `"}]`), nil, LeadRange{}},
		"an unclear consent":    {lead(`"field_data":[{"name":"email","values":["` + leadSecret + `"]}],"custom_disclaimer_responses":[{"checkbox_key":"a","is_checked":"maybe"}]`), nil, LeadRange{}},
		"no time":               {map[string]string{"/555/ads": own, "/901/leads": `{"data":[` + leadJSON("1", "901", leadSecret) + `]}`}, nil, LeadRange{}},
		"no data":               {map[string]string{"/555/ads": own, "/901/leads": `{}`}, nil, LeadRange{}},
		"too many leads":        {map[string]string{"/555/ads": own, "/901/leads": fmt.Sprintf(full, "P2")}, ErrTooManyLeads, LeadRange{}},
		"too many rows":         {map[string]string{"/555/ads": own, "/901/leads": fmt.Sprintf(old, "P2")}, ErrTooManyLeadRows, LeadRange{From: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}},
		"too many ads":          {map[string]string{"/555/ads": fmt.Sprintf(ads, "P2"), "/555/ads P2": fmt.Sprintf(ads, "P3")}, ErrTooManyLeadAds, LeadRange{}},
	} {
		c, _ := leadServer(t, tc.answers)
		got, err := c.ListCampaignLeads(context.Background(), "555", "act_777", tc.r)
		if err == nil || got != nil || (tc.want != nil && !errors.Is(err, tc.want)) || strings.Contains(err.Error(), leadSecret) {
			t.Errorf("%s: %d leads, %v, want %v", name, len(got), err, tc.want)
		}
	}
}
