// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// #820/#821: the per-campaign metrics read projects costInLocalCurrency (not costInUsd) and the
// two lead metrics. Leads are summed only when every element carried them; one omission withdraws
// the total, a negative fails the read.
func TestGetCampaignMetrics_LeadsAndLocalCurrencyCost(t *testing.T) {
	for _, tc := range []struct {
		name      string
		elements  string
		wantLeads *int64
		wantOpens *int64
		wantErr   bool
	}{
		{"every element carries them", `{"impressions":10,"clicks":1,"costInLocalCurrency":"1.00","costInUsd":"9.00","oneClickLeads":2,"oneClickLeadFormOpens":5},` +
			`{"impressions":10,"clicks":1,"costInLocalCurrency":"1.00","costInUsd":"9.00","oneClickLeads":3,"oneClickLeadFormOpens":0}`, ptr64(5), ptr64(5), false},
		{"one element omits leads", `{"impressions":10,"clicks":1,"costInLocalCurrency":"1.00","oneClickLeads":2,"oneClickLeadFormOpens":5},` +
			`{"impressions":10,"clicks":1,"costInLocalCurrency":"1.00","oneClickLeadFormOpens":1}`, nil, ptr64(6), false},
		{"none carries them", `{"impressions":10,"clicks":1,"costInLocalCurrency":"1.00"}`, nil, nil, false},
		{"a negative count fails the read", `{"impressions":10,"clicks":1,"costInLocalCurrency":"1.00","oneClickLeads":-1}`, nil, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var query string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				query = r.URL.RawQuery
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"elements":[`+tc.elements+`]}`)
			}))
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "test-token"}, RuntimeConfig{DefaultAccountID: "512345678"}, WithBaseURL(srv.URL))
			m, err := c.GetCampaignMetrics(context.Background(), "512345678", "123456", model.MetricsWindowToday)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("accepted: %+v", m)
				}
				return
			}
			if err != nil {
				t.Fatalf("GetCampaignMetrics: %v", err)
			}
			if !eq64(m.Leads, tc.wantLeads) || !eq64(m.LeadFormOpens, tc.wantOpens) {
				t.Errorf("leads = %v / %v, want %v / %v", show64(m.Leads), show64(m.LeadFormOpens), show64(tc.wantLeads), show64(tc.wantOpens))
			}
			// Cost is the local-currency figure, never costInUsd.
			if want := int64(strings.Count(tc.elements, `"costInLocalCurrency":"1.00"`)) * 1_000_000; m.CostMicros != want {
				t.Errorf("cost micros = %d, want %d (costInLocalCurrency only)", m.CostMicros, want)
			}
			mu.Lock()
			defer mu.Unlock()
			if !strings.Contains(query, "fields=impressions,clicks,costInLocalCurrency,externalWebsiteConversions,oneClickLeads,oneClickLeadFormOpens") ||
				strings.Contains(query, "costInUsd") {
				t.Errorf("query = %s", query)
			}
		})
	}
}

func ptr64(v int64) *int64 { return &v }

func eq64(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func show64(p *int64) string {
	if p == nil {
		return "nil"
	}
	return fmt.Sprint(*p)
}
