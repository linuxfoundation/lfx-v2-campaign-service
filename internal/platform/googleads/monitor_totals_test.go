// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// #784: the account-wide totals come from one query FROM customer over the monitor's window, with
// no status or channel filter, so a paused or ended campaign's delivery is in them.
func TestReadAccountDeliveryTotals_CustomerQuery(t *testing.T) {
	bodies := make(chan string, 1)
	tokenSrv := httptest.NewServer(http.HandlerFunc(tokenHandler))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		select {
		case bodies <- string(b):
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[
			{"customer":{"currencyCode":"JPY"},"metrics":{"impressions":"39806","clicks":"142","costMicros":"969810000","conversions":11}},
			{"customer":{"currencyCode":"JPY"},"metrics":{"impressions":"bad","clicks":"1","costMicros":"1"}}
		]}`)
	}))
	t.Cleanup(apiSrv.Close)
	fixedNow := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	c := NewClient(testCreds(), testAccount(),
		WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL), WithClock(func() time.Time { return fixedNow }))

	got, err := c.ReadAccountDeliveryTotals(context.Background(), "1234567890", c.MonitorWindow(30))
	if err != nil {
		t.Fatalf("ReadAccountDeliveryTotals: %v", err)
	}
	var body string
	select {
	case body = <-bodies:
	case <-time.After(5 * time.Second):
		t.Fatal("no GAQL request was received")
	}
	if !strings.Contains(body, "FROM customer") || !strings.Contains(body, "2026-11-15") || !strings.Contains(body, "2026-12-14") {
		t.Errorf("query = %s, want a customer-level query over 2026-11-15..2026-12-14", body)
	}
	if strings.Contains(body, "campaign.status") || strings.Contains(body, "advertising_channel_type") {
		t.Errorf("query = %s, want no status or channel filter", body)
	}
	if got.Spend < 969.809999 || got.Spend > 969.810001 || got.Impressions != 39806 || got.Clicks != 142 {
		t.Errorf("totals = %+v, want 969.81 / 39806 / 142", got)
	}
	if got.Conversions == nil || *got.Conversions != 11 {
		t.Errorf("conversions = %v, want 11", got.Conversions)
	}
	if got.Currency != "JPY" {
		t.Errorf("currency = %q, want JPY from customer.currency_code", got.Currency)
	}
	if got.Unmeasured != 1 || got.Source != AccountTotalsSourceCustomerMetrics {
		t.Errorf("unmeasured=%d source=%q, want 1 (the unparseable row) and %q", got.Unmeasured, got.Source, AccountTotalsSourceCustomerMetrics)
	}
}

// A customer with no delivery in the window returns no rows: a zero total, not an error.
func TestReadAccountDeliveryTotals_NoRowsIsZero(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(tokenHandler))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[]}`)
	}))
	t.Cleanup(apiSrv.Close)
	c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL))
	got, err := c.ReadAccountDeliveryTotals(context.Background(), "1234567890", c.MonitorWindow(7))
	if err != nil {
		t.Fatalf("ReadAccountDeliveryTotals: %v", err)
	}
	if got.Spend != 0 || got.Impressions != 0 || got.Clicks != 0 || got.Conversions != nil || got.Unmeasured != 0 {
		t.Errorf("totals = %+v, want zero with conversions absent", got)
	}
}
