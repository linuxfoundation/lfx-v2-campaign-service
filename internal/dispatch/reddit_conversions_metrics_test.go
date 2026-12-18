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

// ReadMetrics counts conversions only for a conversions campaign, for its own event, and only
// while REDDIT_CONVERSIONS_METRICS_ENABLED is "true" (#857).
func TestReddit_ReadMetrics_Conversions(t *testing.T) {
	for _, tc := range []struct {
		name, flag, recorded, snapshot, wantField string
		wantConversions                           bool
	}{
		{"gate off", "", "PURCHASE", ``, "", false},
		{"the recorded default event", "true", "PURCHASE", ``, "CONVERSION_PURCHASE_CLICKS", true},
		// The snapshot is not read: a later config edit replaces it without a create.
		{"the recorded event, not the edited config's", "true", "SIGN_UP", `{"objective":"traffic"}`, "CONVERSION_SIGN_UP_CLICKS", true},
		{"no recorded event, whatever the config says", "true", "", `{}`, "", false},
		{"a recorded value outside the pixel list", "true", "BOGUS", ``, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditMetricsEnabled, "true")
			t.Setenv(constants.EnvRedditConversionsMetricsEnabled, tc.flag)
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
					`"conversion_purchase_clicks":4,"conversion_sign_up_clicks":2}]}}`))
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
			camp := toggleCampaign("t3_c", "t5_ag", "t6_ad")
			camp.Result = json.RawMessage(`{"adGroupId":"t5_ag","adId":"t6_ad","conversionEvent":"` + tc.recorded + `"}`)
			if tc.snapshot != "" {
				camp.ConfigSnapshot = json.RawMessage(tc.snapshot)
			}
			m, err := d.ReadMetrics(context.Background(), "proj", model.ProviderRedditAds, camp, model.MetricsWindowToday)
			if err != nil {
				t.Fatalf("ReadMetrics: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, f := range fields {
				if f != tc.wantField && len(f) > 11 && f[:11] == "CONVERSION_" {
					t.Fatalf("report fields %v request %s, want only %q", fields, f, tc.wantField)
				}
			}
			if tc.wantField != "" && !slices.Contains(fields, tc.wantField) {
				t.Fatalf("report fields %v lack %s", fields, tc.wantField)
			}
			if got := m.Conversions != nil; got != tc.wantConversions {
				t.Fatalf("conversions reported = %v (%v), want %v", got, m.Conversions, tc.wantConversions)
			}
		})
	}
}
