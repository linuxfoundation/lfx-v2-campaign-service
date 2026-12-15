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
// list), and the unfiltered account report also holds a completed campaign the list never
// returns. The account-wide totals are the whole report; the project-scoped read sends no
// unfiltered report.
func TestReddit_AccountWideMonitor_TotalsFromAccountReport(t *testing.T) {
	var unfiltered atomic.Int64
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

	unfiltered.Store(0)
	scoped, err := o.ReadAccountCampaignMetrics(context.Background(), "tlf", model.ProviderRedditAds, "t2_acct", 30)
	if err != nil {
		t.Fatalf("project-scoped read: %v", err)
	}
	if scoped.AccountTotals != nil || unfiltered.Load() != 0 {
		t.Errorf("project-scoped read: totals %+v and %d unfiltered reports, want none of either", scoped.AccountTotals, unfiltered.Load())
	}
}
