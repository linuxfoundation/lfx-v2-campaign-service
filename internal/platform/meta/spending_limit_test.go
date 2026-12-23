// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGetSpendingLimit(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	for _, tc := range []struct {
		name, body string
		want       *SpendingLimit
		wantErr    string
	}{
		{"limit", `{"id":"act_777","currency":"USD","spend_cap":"500000","amount_spent":"123456"}`,
			&SpendingLimit{Currency: "USD", Limit: f(5000), Spent: 1234.56, Remaining: f(3765.44)}, ""},
		{"zero-decimal currency", `{"id":"act_777","currency":"JPY","spend_cap":"5000","amount_spent":"0"}`,
			&SpendingLimit{Currency: "JPY", Limit: f(5000), Remaining: f(5000)}, ""},
		{"spent past the limit", `{"id":"act_777","currency":"USD","spend_cap":"100","amount_spent":"250"}`,
			&SpendingLimit{Currency: "USD", Limit: f(1), Spent: 2.5, Remaining: f(0)}, ""},
		{"no limit", `{"id":"act_777","currency":"USD","spend_cap":"0","amount_spent":"250"}`, &SpendingLimit{Currency: "USD", Spent: 2.5}, ""},
		{"limit not reported", `{"id":"act_777","currency":"USD","amount_spent":"250"}`, &SpendingLimit{Currency: "USD", Spent: 2.5}, ""},
		{"numbers", `{"id":"act_777","currency":"USD","spend_cap":500,"amount_spent":200}`,
			&SpendingLimit{Currency: "USD", Limit: f(5), Spent: 2, Remaining: f(3)}, ""},
		{"another account", `{"id":"act_778","currency":"USD","amount_spent":"250"}`, nil, "names another account"},
		{"unknown currency", `{"id":"act_777","currency":"ZZZ","amount_spent":"250"}`, nil, "currency"},
		{"no spend", `{"id":"act_777","currency":"USD","spend_cap":"100"}`, nil, "amount_spent is missing"},
		{"fractional spend", `{"id":"act_777","currency":"USD","amount_spent":"2.50"}`, nil, "amount_spent is not a whole number"},
		{"negative limit", `{"id":"act_777","currency":"USD","spend_cap":"-1","amount_spent":"2"}`, nil, "spend_cap is not a whole number"},
		{"wrong shape", `{"id":"act_777","currency":"USD","amount_spent":["2"]}`, nil, "expected shape"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/act_777" || r.URL.Query().Get("fields") != "id,currency,spend_cap,amount_spent" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			got, err := biddingClient(srv.URL, 100).GetSpendingLimit(context.Background(), "act_777")
			if tc.wantErr != "" {
				if got != nil || err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("= %+v, %v; want an error saying %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("GetSpendingLimit: %v", err)
			}
			same := func(a, b *float64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
			if got.Currency != tc.want.Currency || got.Spent != tc.want.Spent || !same(got.Limit, tc.want.Limit) || !same(got.Remaining, tc.want.Remaining) {
				t.Fatalf("= %+v, want %+v", got, tc.want)
			}
		})
	}
}
