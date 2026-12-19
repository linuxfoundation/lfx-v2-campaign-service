// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// #931, end to end through the dispatcher, the orchestrator and the ConnectionService: the account
// monitor's rows carry the engagement counts whatever the flag; with LINKEDIN_ADS_REACH_ENABLED
// exactly "true" it makes one reach call and the row carries reach and frequency, otherwise it makes
// none and they are absent.
func TestLinkedIn_AccountMonitor_EngagementAndReachBehindFlag(t *testing.T) {
	for _, tc := range []struct {
		flag string
		on   bool
	}{{"true", true}, {"", false}, {"TRUE", false}} {
		t.Run("flag="+tc.flag, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsReachEnabled, tc.flag)
			var mu sync.Mutex
			reachCalls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.Contains(r.URL.Path, "adAnalytics") && strings.Contains(r.URL.RawQuery, "approximateMemberReach"):
					mu.Lock()
					reachCalls++
					mu.Unlock()
					_, _ = io.WriteString(w, `{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:1001"],"approximateMemberReach":500}]}`)
				case strings.Contains(r.URL.Path, "adAnalytics"):
					_, _ = io.WriteString(w, `{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:1001"],"impressions":1500,"clicks":10,"costInLocalCurrency":"5.00","landingPageClicks":9,"totalEngagements":30}]}`)
				default:
					_, _ = io.WriteString(w, `{"elements":[{"id":1001,"name":"one","status":"ACTIVE"}],"metadata":{}}`)
				}
			}))
			t.Cleanup(srv.Close)
			d := NewLinkedInDispatcher(&scopedConnReader{
				rows: map[string]*model.Connection{model.SystemProjectID: systemLinkedInRow()},
			}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
			svc := linkedInMonitorService(linkedInMonitorOrchestrator(d, map[string][]model.ProjectCampaignScope{
				"tlf": {liRecorded("1001", "538170226")},
			}))
			got, err := svc.MonitorLinkedinAdsAccount(context.Background(), &conn.MonitorLinkedinAdsAccountPayload{ProjectID: "tlf", Days: 30})
			if err != nil {
				t.Fatalf("MonitorLinkedinAdsAccount: %v", err)
			}
			if len(got.Campaigns) != 1 {
				t.Fatalf("campaigns = %d, want 1", len(got.Campaigns))
			}
			e := got.Campaigns[0].Engagement
			if e == nil || e.LandingPageClicks == nil || *e.LandingPageClicks != 9 || e.TotalEngagements == nil || *e.TotalEngagements != 30 {
				t.Fatalf("engagement = %+v, want landing page clicks 9 and total engagements 30", e)
			}
			if tc.on != (e.Reach != nil && *e.Reach == 500 && e.Frequency != nil && *e.Frequency == 3) {
				t.Errorf("reach/frequency = %v/%v, want 500/3 only when on (on=%v)", e.Reach, e.Frequency, tc.on)
			}
			mu.Lock()
			defer mu.Unlock()
			if (reachCalls == 1) != tc.on || reachCalls > 1 {
				t.Errorf("reach calls = %d, want 1 only when the flag is on (on=%v)", reachCalls, tc.on)
			}
		})
	}
}
