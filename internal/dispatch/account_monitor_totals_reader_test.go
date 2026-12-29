// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

// #784, end to end through the real Google Ads dispatcher and the orchestrator: the account read
// lists no ENABLED campaign, while the customer-level query reports the account's delivery from
// campaigns that have since paused or ended. The account-wide read's totals are that delivery,
// labelled with the customer's currency; the project-scoped read never makes the customer query.
func TestGoogleAds_AccountWideMonitor_TotalsFromCustomerQuery(t *testing.T) {
	var customerQueries atomic.Int64
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "FROM customer") {
			customerQueries.Add(1)
			_, _ = io.WriteString(w, `{"results":[{"customer":{"currencyCode":"EUR"},
				"metrics":{"impressions":"39806","clicks":"142","costMicros":"969810000","conversions":11}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"results":[]}`)
	}))
	t.Cleanup(apiSrv.Close)
	d := NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL),
	)
	o := service.NewOrchestrator(accountTotalsCampaigns{monitorScopeCampaigns{live: map[string][]model.ProjectCampaignScope{
		"cncf": {{PlatformCampaignID: "111", Result: []byte(`{"customerId":"1234567890"}`)}},
	}}}, nil, map[model.Provider]service.PlatformDispatcher{model.ProviderGoogleAds: d})

	read, err := o.ReadAccountCampaignMetricsAccountWide(context.Background(), "cncf", model.ProviderGoogleAds, "1234567890", 30)
	if err != nil {
		t.Fatalf("account-wide read: %v", err)
	}
	if len(read.Rows) != 0 {
		t.Errorf("rows = %+v, want none", read.Rows)
	}
	tot := read.AccountTotals
	if tot == nil || tot.Spend < 969.809999 || tot.Spend > 969.810001 || tot.Impressions != 39806 || tot.Clicks != 142 ||
		tot.Source != googleads.AccountTotalsSourceCustomerMetrics {
		t.Fatalf("account totals = %+v, want the customer query's 969.81 / 39806 / 142", tot)
	}
	if read.Currency != "EUR" {
		t.Errorf("currency = %q, want EUR from the customer query (no campaign is listed)", read.Currency)
	}
	if n := customerQueries.Load(); n != 1 {
		t.Errorf("customer queries = %d, want 1", n)
	}

	customerQueries.Store(0)
	scoped, err := o.ReadAccountCampaignMetrics(context.Background(), "cncf", model.ProviderGoogleAds, "1234567890", 30)
	if err != nil {
		t.Fatalf("project-scoped read: %v", err)
	}
	if scoped.AccountTotals != nil || customerQueries.Load() != 0 {
		t.Errorf("project-scoped read: totals %+v and %d customer queries, want none of either", scoped.AccountTotals, customerQueries.Load())
	}
}

// #784 for Reddit, end to end: the only listed campaign is PAUSED (left out of the account-wide
// list, and sent no report there, #1178), and the unfiltered account report also holds a completed campaign the list never
// returns. The account-wide totals are the whole report; the project-scoped read sends no
// unfiltered report.
func TestReddit_AccountWideMonitor_TotalsFromAccountReport(t *testing.T) {
	var unfiltered, filtered atomic.Int64
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	t.Cleanup(tok.Close)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/reports"):
			var req struct {
				Data struct {
					Filter string `json:"filter"`
				} `json:"data"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Data.Filter == "" {
				unfiltered.Add(1)
				_, _ = w.Write([]byte(`{"data":{"metrics":[` +
					`{"campaign_id":"t2_c1","impressions":1000,"clicks":150,"spend":25000000},` +
					`{"campaign_id":"t2_done","impressions":4000,"clicks":20,"spend":75000000}]}}`))
				return
			}
			filtered.Add(1)
			_, _ = w.Write([]byte(`{"data":{"metrics":[{"campaign_id":"t2_c1","impressions":1000,"clicks":150,"spend":25000000}]}}`))
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = w.Write([]byte(`{"data":{"campaigns":[{"id":"t2_c1","name":"tlf","configured_status":"PAUSED"}]}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"id":"t2_acct","currency":"USD"}}`))
		}
	}))
	t.Cleanup(api.Close)
	d := NewRedditDispatcher(&scopedConnReader{
		rows: map[string]*model.Connection{model.SystemProjectID: systemRedditConnFor("t2_acct")},
	}, identityEncryptor{}, reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL(tok.URL))
	o := service.NewOrchestrator(accountTotalsCampaigns{monitorScopeCampaigns{live: tlfRedditScope}}, nil,
		map[model.Provider]service.PlatformDispatcher{model.ProviderRedditAds: d})

	read, err := o.ReadAccountCampaignMetricsAccountWide(context.Background(), "tlf", model.ProviderRedditAds, "t2_acct", 30)
	if err != nil {
		t.Fatalf("account-wide read: %v", err)
	}
	if len(read.Rows) != 0 {
		t.Errorf("rows = %+v, want none (the PAUSED campaign is left out)", read.Rows)
	}
	tot := read.AccountTotals
	if tot == nil || tot.Spend != 100 || tot.Impressions != 5000 || tot.Clicks != 170 || tot.Source != reddit.AccountTotalsSourceAccountReport {
		t.Fatalf("account totals = %+v, want the whole report's 100 / 5000 / 170", tot)
	}
	if n := unfiltered.Load(); n != 1 {
		t.Errorf("unfiltered reports = %d, want 1", n)
	}
	if n := filtered.Load(); n != 0 {
		t.Errorf("per-campaign reports = %d, want none for a PAUSED campaign", n)
	}

	unfiltered.Store(0)
	scoped, err := o.ReadAccountCampaignMetrics(context.Background(), "tlf", model.ProviderRedditAds, "t2_acct", 30)
	if err != nil {
		t.Fatalf("project-scoped read: %v", err)
	}
	if scoped.AccountTotals != nil || unfiltered.Load() != 0 {
		t.Errorf("project-scoped read: totals %+v and %d unfiltered reports, want none of either", scoped.AccountTotals, unfiltered.Load())
	}
	if n := filtered.Load(); n != 1 || len(scoped.Rows) != 1 {
		t.Errorf("project-scoped read: %d per-campaign reports and %d rows, want the project's own PAUSED campaign", n, len(scoped.Rows))
	}
}

// midnightClock reads 23:59:59 UTC on 14 Dec until crossed is set, and 00:00:01 on 15 Dec after:
// a read whose two halves each resolved their own window would cover different days.
func midnightClock(crossed *atomic.Bool) func() time.Time {
	return func() time.Time {
		if crossed.Load() {
			return time.Date(2026, 12, 15, 0, 0, 1, 0, time.UTC)
		}
		return time.Date(2026, 12, 14, 23, 59, 59, 0, time.UTC)
	}
}

// Copilot on #788: the account-wide totals read must cover the same days as the campaign read. The
// clock crosses UTC midnight as soon as the campaign metrics query arrives; the customer query
// must still read 2026-12-08..2026-12-14, the campaign read's 7-day window.
func TestGoogleAds_AccountWideTotals_SameWindowAcrossMidnight(t *testing.T) {
	var crossed atomic.Bool
	customerQuery := make(chan string, 1)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(req.Query, "FROM customer"):
			select {
			case customerQuery <- req.Query:
			default:
			}
		case strings.Contains(req.Query, "segments.date"):
			if !strings.Contains(req.Query, "'2026-12-08' AND '2026-12-14'") {
				t.Errorf("campaign query = %s, want the 2026-12-08..2026-12-14 window", req.Query)
			}
			crossed.Store(true)
		}
		_, _ = io.WriteString(w, `{"results":[]}`)
	}))
	t.Cleanup(apiSrv.Close)
	d := NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL), googleads.WithClock(midnightClock(&crossed)),
	)
	o := service.NewOrchestrator(accountTotalsCampaigns{monitorScopeCampaigns{}}, nil,
		map[model.Provider]service.PlatformDispatcher{model.ProviderGoogleAds: d})

	if _, err := o.ReadAccountCampaignMetricsAccountWide(context.Background(), "cncf", model.ProviderGoogleAds, "1234567890", 7); err != nil {
		t.Fatalf("account-wide read: %v", err)
	}
	if !crossed.Load() {
		t.Fatal("the campaign metrics query never arrived")
	}
	select {
	case q := <-customerQuery:
		if !strings.Contains(q, "'2026-12-08' AND '2026-12-14'") {
			t.Errorf("customer query = %s, want the campaign read's 2026-12-08..2026-12-14 window, not one re-resolved after midnight", q)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no customer query was made")
	}
}

// The same for Reddit: the clock crosses midnight once the campaign list is served, and the
// unfiltered totals report must start and end where the per-campaign report does.
func TestReddit_AccountWideTotals_SameWindowAcrossMidnight(t *testing.T) {
	var crossed atomic.Bool
	ranges := make(chan [2]string, 4)
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	t.Cleanup(tok.Close)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/reports"):
			var req struct {
				Data struct {
					StartsAt string `json:"starts_at"`
					EndsAt   string `json:"ends_at"`
					Filter   string `json:"filter"`
				} `json:"data"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			select {
			case ranges <- [2]string{req.Data.StartsAt, req.Data.EndsAt}:
			default:
			}
			if req.Data.Filter == "" {
				_, _ = w.Write([]byte(`{"data":{"metrics":[{"campaign_id":"t2_c1","impressions":1000,"clicks":150,"spend":25000000}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"metrics":[{"campaign_id":"t2_c1","impressions":1000,"clicks":150,"spend":25000000}]}}`))
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			crossed.Store(true)
			_, _ = w.Write([]byte(`{"data":{"campaigns":[{"id":"t2_c1","name":"tlf","configured_status":"ACTIVE"}]}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"id":"t2_acct","currency":"USD"}}`))
		}
	}))
	t.Cleanup(api.Close)
	d := NewRedditDispatcher(&scopedConnReader{
		rows: map[string]*model.Connection{model.SystemProjectID: systemRedditConnFor("t2_acct")},
	}, identityEncryptor{}, reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL(tok.URL), reddit.WithNowFunc(midnightClock(&crossed)))
	o := service.NewOrchestrator(accountTotalsCampaigns{monitorScopeCampaigns{live: tlfRedditScope}}, nil,
		map[model.Provider]service.PlatformDispatcher{model.ProviderRedditAds: d})

	if _, err := o.ReadAccountCampaignMetricsAccountWide(context.Background(), "tlf", model.ProviderRedditAds, "t2_acct", 7); err != nil {
		t.Fatalf("account-wide read: %v", err)
	}
	close(ranges)
	var got [][2]string
	for r := range ranges {
		got = append(got, r)
	}
	if len(got) != 2 {
		t.Fatalf("reports = %v, want the per-campaign report and the unfiltered one", got)
	}
	if got[0] != got[1] || !strings.HasPrefix(got[0][0], "2026-12-08") || !strings.HasPrefix(got[0][1], "2026-12-14") {
		t.Errorf("report ranges = %v, want both 2026-12-08..2026-12-14", got)
	}
}
