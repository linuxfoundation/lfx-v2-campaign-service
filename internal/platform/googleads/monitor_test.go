// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestListAccountCampaigns_UsesInjectedClockNotWallClock pins a real defect found in round-14
// review: ListAccountCampaigns' [start, end] date window used to be computed by its caller
// (internal/dispatch/googleads.go) from the bare wall clock, unlike the equivalent Meta/LinkedIn
// windows, which already read the client's injected clock (see the sibling test of this name in
// internal/platform/meta and internal/platform/linkedin). That made Google's monitor window the
// only one of the four platforms that could not be pinned deterministically in a test. The
// window now comes from c.now, set here to a fixed value nowhere near the actual wall clock, so
// a test that failed to route through c.now would render a date range far outside what this
// test asserts.
func TestListAccountCampaigns_UsesInjectedClockNotWallClock(t *testing.T) {
	var mu sync.Mutex
	var gotBody string
	tokenSrv := httptest.NewServer(http.HandlerFunc(tokenHandler))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		// Only the metrics query carries the window; the attribute-only query (#751) has none.
		if strings.Contains(string(b), "segments.date") {
			mu.Lock()
			gotBody = string(b)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[]}`)
	}))
	t.Cleanup(apiSrv.Close)

	fixedNow := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	c := NewClient(testCreds(), testAccount(),
		WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL), WithClock(func() time.Time { return fixedNow }))

	if _, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7); err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}

	mu.Lock()
	body := gotBody
	mu.Unlock()
	// days=7 ending 2026-09-17 (inclusive) starts 2026-09-11 — the same days-1 convention the
	// LinkedIn/Meta/Reddit monitor dispatchers share. A wall-clock-derived window would not
	// contain this literal range regardless of when the test happens to run.
	if !strings.Contains(body, "2026-09-11") || !strings.Contains(body, "2026-09-17") {
		t.Errorf("query body = %s, want it to contain the injected-clock window 2026-09-11..2026-09-17", body)
	}
}

// TestListAccountCampaigns_MalformedMetrics_MarksFetchFailed pins a round-19 review fix: a
// campaign row whose GAQL metrics fields fail to parse used to be silently skipped — no
// FetchFailed marker was ever set anywhere in this package — so the rule engine (which already
// defensively checks FetchFailed) could never actually reach that branch and instead read the
// row's zero-valued accumulator as a genuine "no delivery" measurement.
func TestListAccountCampaigns_MalformedMetrics_MarksFetchFailed(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(tokenHandler))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{
			"campaign":{"id":"111","name":"Campaign One","status":"ENABLED","advertisingChannelType":"SEARCH"},
			"campaignBudget":{"amountMicros":"5000000"},
			"metrics":{"impressions":"not-a-number","clicks":"50","costMicros":"12500000"}
		}]}`)
	}))
	t.Cleanup(apiSrv.Close)

	c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL))

	rows, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1: %+v", len(rows), rows)
	}
	if !rows[0].FetchFailed {
		t.Errorf("row for campaign 111 = %+v, want FetchFailed=true for a campaign whose metrics failed to parse", rows[0])
	}
	if rows[0].Impressions != 0 || rows[0].Clicks != 0 || rows[0].SpendUSD != 0 {
		t.Errorf("row for campaign 111 = %+v, want zero metrics (never fabricated) alongside FetchFailed", rows[0])
	}
}

// TestListAccountCampaigns_MalformedBudget_MarksFetchFailed pins a round-24 review fix: a
// present but unparseable campaign_budget.amount_micros used to silently
// become a real $0 daily budget via microsToUSD, which returned 0 on any parse error with no
// signal to the caller. The rule engine could then read that fabricated $0 as a real budget-less
// campaign instead of unknown upstream data. Contrast with an empty amount_micros (no budget set
// at all) and the -1 sentinel, both legitimate zero budgets — see
// TestMicrosToUSD_EmptyAndSentinelAreNotFailures.
func TestListAccountCampaigns_MalformedBudget_MarksFetchFailed(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(tokenHandler))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{
			"campaign":{"id":"222","name":"Campaign Two","status":"ENABLED","advertisingChannelType":"SEARCH"},
			"campaignBudget":{"amountMicros":"not-a-number"},
			"metrics":{"impressions":"100","clicks":"5","costMicros":"2500000"}
		}]}`)
	}))
	t.Cleanup(apiSrv.Close)

	c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL))

	rows, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1: %+v", len(rows), rows)
	}
	if !rows[0].FetchFailed {
		t.Errorf("row for campaign 222 = %+v, want FetchFailed=true for a campaign whose budget failed to parse", rows[0])
	}
	if rows[0].BudgetDailyUSD != 0 {
		t.Errorf("row for campaign 222 = %+v, want BudgetDailyUSD=0 (never fabricated) alongside FetchFailed", rows[0])
	}
}

// TestListAccountCampaigns_MalformedBudgetOnLaterRow_MarksFetchFailed pins a round-25 review
// fix: the budget/FetchFailed check used to run only inside the `if !ok` first-sighting block,
// so a malformed amount_micros on a later GAQL row for an already-seen campaign id was never
// checked. segments.date makes this query legitimately multi-row per campaign (see the doc
// comment above ListAccountCampaigns), so a single-row fixture like
// TestListAccountCampaigns_MalformedBudget_MarksFetchFailed cannot exercise this: the malformed
// value lands on the campaign's first (and only) row either way. This fixture puts a parseable
// budget on the first row and the malformed one on the second, for the same campaign id.
func TestListAccountCampaigns_MalformedBudgetOnLaterRow_MarksFetchFailed(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(tokenHandler))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[
			{
				"campaign":{"id":"222","name":"Campaign Two","status":"ENABLED","advertisingChannelType":"SEARCH"},
				"campaignBudget":{"amountMicros":"5000000"},
				"metrics":{"impressions":"100","clicks":"5","costMicros":"2500000"}
			},
			{
				"campaign":{"id":"222","name":"Campaign Two","status":"ENABLED","advertisingChannelType":"SEARCH"},
				"campaignBudget":{"amountMicros":"not-a-number"},
				"metrics":{"impressions":"50","clicks":"2","costMicros":"1000000"}
			}
		]}`)
	}))
	t.Cleanup(apiSrv.Close)

	c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL))

	rows, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1: %+v", len(rows), rows)
	}
	if !rows[0].FetchFailed {
		t.Errorf("row for campaign 222 = %+v, want FetchFailed=true — the second row's budget failed to parse even though the first row's parsed fine", rows[0])
	}
	// The first row's parsed budget is deliberately kept rather than zeroed — see the call-site
	// comment in ListAccountCampaigns — but FetchFailed=true still tells the caller not to trust
	// it at face value.
	if rows[0].BudgetDailyUSD != 5 {
		t.Errorf("row for campaign 222 = %+v, want BudgetDailyUSD=5 (the first row's parsed value, kept as-is)", rows[0])
	}
	if rows[0].Impressions != 150 || rows[0].Clicks != 7 {
		t.Errorf("row for campaign 222 = %+v, want metrics from both rows accumulated (150 impressions, 7 clicks)", rows[0])
	}
}

// TestListAccountCampaigns_MalformedBudgetOnFirstRow_LaterRowRecovers pins a round-29 review
// fix: BudgetDailyUSD used to be assigned only on first sighting, so a malformed amount_micros on
// the FIRST row for a campaign left BudgetDailyUSD stuck at 0 forever even when a later row for
// the same campaign carried a parseable value — the mirror image of
// TestListAccountCampaigns_MalformedBudgetOnLaterRow_MarksFetchFailed above. FetchFailed=true
// still tells the caller the budget was inconsistent across rows, but the recovered numeric
// value should no longer be discarded once a good one is seen.
func TestListAccountCampaigns_MalformedBudgetOnFirstRow_LaterRowRecovers(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(tokenHandler))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[
			{
				"campaign":{"id":"333","name":"Campaign Three","status":"ENABLED","advertisingChannelType":"SEARCH"},
				"campaignBudget":{"amountMicros":"not-a-number"},
				"metrics":{"impressions":"50","clicks":"2","costMicros":"1000000"}
			},
			{
				"campaign":{"id":"333","name":"Campaign Three","status":"ENABLED","advertisingChannelType":"SEARCH"},
				"campaignBudget":{"amountMicros":"5000000"},
				"metrics":{"impressions":"100","clicks":"5","costMicros":"2500000"}
			}
		]}`)
	}))
	t.Cleanup(apiSrv.Close)

	c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL))

	rows, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1: %+v", len(rows), rows)
	}
	if !rows[0].FetchFailed {
		t.Errorf("row for campaign 333 = %+v, want FetchFailed=true — the first row's budget failed to parse", rows[0])
	}
	if rows[0].BudgetDailyUSD != 5 {
		t.Errorf("row for campaign 333 = %+v, want BudgetDailyUSD=5 (recovered from the second row, not stuck at 0)", rows[0])
	}
	if rows[0].Impressions != 150 || rows[0].Clicks != 7 {
		t.Errorf("row for campaign 333 = %+v, want metrics from both rows accumulated (150 impressions, 7 clicks)", rows[0])
	}
}

// TestMicrosToUSD_EmptyAndSentinelAreNotFailures pins the legitimate-zero-budget cases that
// must NOT set FetchFailed, so a future edit can't collapse them into the malformed-input case
// above.
func TestMicrosToUSD_EmptyAndSentinelAreNotFailures(t *testing.T) {
	for _, s := range []string{"", "  ", "-1"} {
		usd, ok := microsToUSD(s)
		if !ok {
			t.Errorf("microsToUSD(%q) ok = false, want true (a legitimate zero budget, not malformed data)", s)
		}
		if usd != 0 {
			t.Errorf("microsToUSD(%q) = %v, want 0", s, usd)
		}
	}
	if usd, ok := microsToUSD("garbage"); ok || usd != 0 {
		t.Errorf("microsToUSD(%q) = (%v, %v), want (0, false)", "garbage", usd, ok)
	}
	// Only Google's exact -1 sentinel is a legitimate zero; any other negative value is
	// malformed data, not a variant of "no budget set" (round-24 review).
	if usd, ok := microsToUSD("-5"); ok || usd != 0 {
		t.Errorf("microsToUSD(%q) = (%v, %v), want (0, false)", "-5", usd, ok)
	}
}

// The account-monitor query selects customer.currency_code, and each campaign row carries it
// (#454): the budget and cost it reads are in that currency, which the rule engine sizes its money
// thresholds in.
func TestListAccountCampaigns_ReadsCustomerCurrency(t *testing.T) {
	var mu sync.Mutex
	var gotBody string
	tokenSrv := httptest.NewServer(http.HandlerFunc(tokenHandler))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		if gotBody == "" { // the monitor read; a SEARCH row's impression share query follows (#817)
			gotBody = string(b)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{
			"customer":{"currencyCode":"KWD"},
			"campaign":{"id":"111","name":"Campaign One","status":"ENABLED","advertisingChannelType":"SEARCH"},
			"campaignBudget":{"amountMicros":"1000000"},
			"metrics":{"impressions":"100","clicks":"5","costMicros":"2000000"}
		}]}`)
	}))
	t.Cleanup(apiSrv.Close)

	c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL))
	rows, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	mu.Lock()
	body := gotBody
	mu.Unlock()
	if !strings.Contains(body, "SELECT customer.currency_code, ") {
		t.Errorf("query body = %s, want it to select customer.currency_code", body)
	}
	if len(rows) != 1 || rows[0].CurrencyCode != "KWD" {
		t.Errorf("rows = %+v, want one row with CurrencyCode KWD", rows)
	}
}

// A customer.currency_code that is not a JSON string costs only the currency, never the account's
// metrics read (#454 review).
func TestListAccountCampaigns_NonStringCurrencyKeepsTheRead(t *testing.T) {
	for _, raw := range []string{`840`, `{"code":"USD"}`, `["USD"]`, `true`, `null`} {
		t.Run(raw, func(t *testing.T) {
			tokenSrv := httptest.NewServer(http.HandlerFunc(tokenHandler))
			t.Cleanup(tokenSrv.Close)
			apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[{
					"customer":{"currencyCode":`+raw+`},
					"campaign":{"id":"111","name":"Campaign One","status":"ENABLED","advertisingChannelType":"SEARCH"},
					"campaignBudget":{"amountMicros":"1000000"},
					"metrics":{"impressions":"100","clicks":"5","costMicros":"2000000"}
				}]}`)
			}))
			t.Cleanup(apiSrv.Close)
			c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL))
			rows, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7)
			if err != nil {
				t.Fatalf("ListAccountCampaigns: %v — an unreadable currency must not fail the read", err)
			}
			if len(rows) != 1 || rows[0].CurrencyCode != "" || rows[0].Impressions != 100 || rows[0].FetchFailed {
				t.Errorf("rows = %+v, want the measured row with no currency", rows)
			}
		})
	}
}

// Repeated rows for one campaign keep the first row's code only while every later row agrees; a
// disagreement or a missing code clears it for good (#454 review).
func TestListAccountCampaigns_RepeatedRowsCurrency(t *testing.T) {
	row := func(currency string) string {
		cust := `"customer":{},`
		if currency != "" {
			cust = `"customer":{"currencyCode":"` + currency + `"},`
		}
		return `{` + cust + `"campaign":{"id":"111","name":"c","status":"ENABLED","advertisingChannelType":"SEARCH"},
			"campaignBudget":{"amountMicros":"1000000"},"metrics":{"impressions":"10","clicks":"1","costMicros":"1000000"}}`
	}
	for _, tc := range []struct {
		name  string
		codes []string
		want  string
	}{
		{"all agree", []string{"USD", "USD", "USD"}, "USD"},
		{"disagree", []string{"USD", "JPY"}, ""},
		{"missing then present", []string{"", "USD"}, ""},
		{"present then missing", []string{"USD", ""}, ""},
		{"cleared stays cleared", []string{"USD", "JPY", "USD"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts := make([]string, len(tc.codes))
			for i, c := range tc.codes {
				parts[i] = row(c)
			}
			body := `{"results":[` + strings.Join(parts, ",") + `]}`
			tokenSrv := httptest.NewServer(http.HandlerFunc(tokenHandler))
			t.Cleanup(tokenSrv.Close)
			apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, body)
			}))
			t.Cleanup(apiSrv.Close)
			c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL))
			rows, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7)
			if err != nil {
				t.Fatalf("ListAccountCampaigns: %v", err)
			}
			if len(rows) != 1 || rows[0].CurrencyCode != tc.want {
				t.Errorf("rows = %+v, want one campaign with CurrencyCode %q", rows, tc.want)
			}
		})
	}
}

// Each campaign's own flight (#932) is read by an attribute-only query of its own, by the v23+
// names, never in the metrics query, so a refusal costs only the dates. Each row carries it as
// account-local calendar days: an open-ended campaign has no end, and a value of any other shape
// is absent, never a guessed day.
func TestListAccountCampaigns_ReadsCampaignFlight(t *testing.T) {
	const body = `{"results":[{
			"campaign":{"id":"111","name":"Dated","status":"ENABLED","advertisingChannelType":"DEMAND_GEN",
				"startDateTime":"2026-12-11 00:00:00","endDateTime":"2027-03-01 23:59:59"},
			"campaignBudget":{"amountMicros":"1000000"},
			"metrics":{"impressions":"100","clicks":"5","costMicros":"2000000"}
		},{
			"campaign":{"id":"222","name":"Open-ended","status":"ENABLED","advertisingChannelType":"DEMAND_GEN",
				"startDateTime":"2026-12-01 00:00:00"},
			"campaignBudget":{"amountMicros":"1000000"},
			"metrics":{"impressions":"100","clicks":"5","costMicros":"2000000"}
		},{
			"campaign":{"id":"333","name":"Odd","status":"ENABLED","advertisingChannelType":"DEMAND_GEN",
				"startDateTime":"2026-12-01","endDateTime":"soon"},
			"campaignBudget":{"amountMicros":"1000000"},
			"metrics":{"impressions":"100","clicks":"5","costMicros":"2000000"}
		}]}`
	read := func(t *testing.T, refuseFlight bool) ([]AccountCampaignRow, []string) {
		var mu sync.Mutex
		var queries []string
		tokenSrv := httptest.NewServer(http.HandlerFunc(tokenHandler))
		t.Cleanup(tokenSrv.Close)
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			var req struct {
				Query string `json:"query"`
			}
			_ = json.Unmarshal(b, &req)
			mu.Lock()
			queries = append(queries, req.Query)
			mu.Unlock()
			if refuseFlight && strings.Contains(req.Query, "start_date_time") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"code":400}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(apiSrv.Close)
		c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL))
		rows, err := c.ListAccountCampaigns(context.Background(), "1234567890", 7)
		if err != nil {
			t.Fatalf("ListAccountCampaigns: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		return rows, append([]string(nil), queries...)
	}

	rows, queries := read(t, false)
	var flight []string
	for _, q := range queries {
		if strings.Contains(q, "start_date_time") {
			flight = append(flight, q)
		}
	}
	if len(flight) != 1 || !strings.Contains(flight[0], "campaign.start_date_time, campaign.end_date_time") ||
		strings.Contains(flight[0], "segments.date") || strings.Contains(flight[0], "metrics.") {
		t.Errorf("flight queries = %q, want one attribute-only query of start_date_time and end_date_time", flight)
	}
	want := map[string][2]string{"111": {"2026-12-11", "2027-03-01"}, "222": {"2026-12-01", ""}, "333": {"", ""}}
	if len(rows) != len(want) {
		t.Fatalf("rows = %+v, want %d", rows, len(want))
	}
	for _, r := range rows {
		if got := [2]string{r.StartDate, r.EndDate}; got != want[r.CampaignID] {
			t.Errorf("campaign %s flight = %v, want %v", r.CampaignID, got, want[r.CampaignID])
		}
	}

	// Refused: the read still succeeds, with every row's dates absent.
	rows, _ = read(t, true)
	if len(rows) != len(want) {
		t.Fatalf("refused flight read: rows = %+v, want %d", rows, len(want))
	}
	for _, r := range rows {
		if r.StartDate != "" || r.EndDate != "" || r.FetchFailed {
			t.Errorf("refused flight read: campaign %s = %q..%q (fetch failed %v), want no dates and a trusted row",
				r.CampaignID, r.StartDate, r.EndDate, r.FetchFailed)
		}
	}
}
