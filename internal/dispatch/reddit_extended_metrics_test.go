// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// ReadMetrics requests reach, frequency, engaged clicks and the video counters only while
// REDDIT_EXTENDED_METRICS_ENABLED is exactly "true" (#868); otherwise the request names only the
// base fields and the result carries none of them.
func TestReddit_ReadMetrics_Extended(t *testing.T) {
	base := []string{"CAMPAIGN_ID", "IMPRESSIONS", "CLICKS", "SPEND"}
	for _, tc := range []struct {
		name, flag string
		on         bool
	}{
		{"unset", "", false},
		{"not exactly true", "TRUE", false},
		{"on", "true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditMetricsEnabled, "true")
			t.Setenv(constants.EnvRedditExtendedMetricsEnabled, tc.flag)
			var mu sync.Mutex
			var fields []string
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Data struct {
						Fields []string `json:"fields"`
					} `json:"data"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				fields = body.Data.Fields
				mu.Unlock()
				_, _ = w.Write([]byte(`{"data":{"metrics":[{"campaign_id":"t3_c","impressions":1000,"clicks":10,"spend":5000000,` +
					`"reach":400,"frequency":2.5,"engaged_click":3,"video_started":9}]}}`))
			}))
			defer api.Close()
			tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
			}))
			defer tok.Close()
			d := NewRedditDispatcher(
				fakeConnReader{conn: activeRedditConn(goodRedditCreds)}, identityEncryptor{},
				reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL(tok.URL),
			)
			m, err := d.ReadMetrics(context.Background(), "proj", model.ProviderRedditAds, toggleCampaign("t3_c", "t5_ag", "t6_ad"), model.MetricsWindowToday)
			if err != nil {
				t.Fatalf("ReadMetrics: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if got := !slices.Equal(fields, base); got != tc.on {
				t.Fatalf("report fields = %v; extended requested = %v, want %v", fields, got, tc.on)
			}
			if got := m.Reach != nil && m.Frequency != nil && m.EngagedClicks != nil && m.VideoStarted != nil; got != tc.on {
				t.Fatalf("reach %v, frequency %v, engaged %v, video started %v; want present = %v", m.Reach, m.Frequency, m.EngagedClicks, m.VideoStarted, tc.on)
			}
			if !tc.on && (m.Reach != nil || m.Frequency != nil || m.EngagedClicks != nil || m.VideoStarted != nil) {
				t.Fatalf("flag off reported extended values: %+v", m)
			}
		})
	}
}
