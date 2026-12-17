// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
)

// costCurrencyUpstream answers every adAnalytics request with one element and the ad account
// read (#821) with `account`, counting the account reads.
type costCurrencyUpstream struct {
	mu           sync.Mutex
	accountReads int
	account      func(w http.ResponseWriter, r *http.Request)
}

func (u *costCurrencyUpstream) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/adAccounts/") {
			u.mu.Lock()
			u.accountReads++
			u.mu.Unlock()
			u.account(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		value := "urn:li:function:8"
		switch {
		case strings.Contains(r.URL.RawQuery, "MEMBER_SENIORITY"):
			value = "urn:li:seniority:5"
		case strings.Contains(r.URL.RawQuery, "MEMBER_INDUSTRY"):
			value = "urn:li:industry:4"
		case strings.Contains(r.URL.RawQuery, "MEMBER_COMPANY_SIZE"):
			value = "SIZE_11_TO_50"
		case strings.Contains(r.URL.RawQuery, "MEMBER_COUNTRY_V2"):
			value = "urn:li:geo:103644278"
		}
		_, _ = fmt.Fprintf(w, `{"elements":[{"pivotValues":[%q],"impressions":100,"clicks":5,"costInLocalCurrency":"2.5"}]}`, value)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (u *costCurrencyUpstream) reads() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.accountReads
}

func failingAccountRead(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = io.WriteString(w, `{"message":"boom"}`)
}

func costCurrencyDispatcher(srvURL string) *LinkedInDispatcher {
	return NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(srvURL), linkedin.WithClock(func() time.Time { return time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC) }))
}

// #821: the ad account read only labels the cost. When it fails the metrics still answer, with
// no currency, and the failure is not remembered: the next read asks the account again.
func TestLinkedIn_ReadMetrics_FailedCurrencyReadLeavesCurrencyAbsent(t *testing.T) {
	up := &costCurrencyUpstream{account: failingAccountRead}
	d := costCurrencyDispatcher(up.server(t).URL)
	for i := range 2 {
		m, err := d.ReadMetrics(context.Background(), "proj", model.ProviderLinkedInAds,
			&model.Campaign{PlatformCampaignID: "555"}, model.MetricsWindowLast7Days)
		if err != nil {
			t.Fatalf("read %d: a failed currency read failed the metrics: %v", i, err)
		}
		if m.Currency != "" || m.Impressions != 100 || m.CostMicros != 2_500_000 {
			t.Errorf("read %d = %+v, want the metrics with no currency", i, m)
		}
	}
	if n := up.reads(); n != 2 {
		t.Errorf("ad account read %d times over two metrics reads, want 2 (a failure is not cached)", n)
	}
}

// #821: a hung ad account read is cut off at linkedInCostCurrencyTimeout, not left to hold an
// answered metrics read for the rest of the caller's budget.
func TestLinkedIn_ReadMetrics_SlowCurrencyReadIsCappedOnItsOwn(t *testing.T) {
	old := linkedInCostCurrencyTimeout
	linkedInCostCurrencyTimeout = 50 * time.Millisecond
	t.Cleanup(func() { linkedInCostCurrencyTimeout = old })
	up := &costCurrencyUpstream{account: func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}}
	d := costCurrencyDispatcher(up.server(t).URL)
	start := time.Now()
	m, err := d.ReadMetrics(context.Background(), "proj", model.ProviderLinkedInAds,
		&model.Campaign{PlatformCampaignID: "555"}, model.MetricsWindowLast7Days)
	if err != nil {
		t.Fatalf("a slow currency read failed the metrics: %v", err)
	}
	if m.Currency != "" {
		t.Errorf("currency = %q, want absent", m.Currency)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("metrics read took %v: the currency read was not capped", elapsed)
	}
}

// #821: the same for the audience read — buckets intact, account_currency absent.
func TestLinkedIn_ReadAudience_FailedCurrencyReadLeavesCurrencyAbsent(t *testing.T) {
	up := &costCurrencyUpstream{account: failingAccountRead}
	d := costCurrencyDispatcher(up.server(t).URL)
	ai, err := d.ReadLinkedInAudienceInsights(context.Background(), "proj", model.ProviderLinkedInAds,
		model.MetricsWindowLast30Days, ownScope(`{"campaignId":"555","accountId":"123456789"}`))
	if err != nil {
		t.Fatalf("a failed currency read failed the audience read: %v", err)
	}
	if ai.AccountCurrency != "" || len(ai.Buckets) != 5 {
		t.Errorf("result = %+v, want five buckets and no account currency", ai)
	}
	if up.reads() != 1 {
		t.Errorf("ad account read %d times, want 1", up.reads())
	}
}
