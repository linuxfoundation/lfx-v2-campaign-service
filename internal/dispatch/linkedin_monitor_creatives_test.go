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

// TestLinkedIn_AccountMonitor_NoCreativesBehindFlag (#693), end to end through the dispatcher, the
// orchestrator and the ConnectionService: with LINKEDIN_ADS_MONITOR_CREATIVES_ENABLED exactly
// "true", the monitor reads the ACTIVE campaigns' creatives and raises the HIGH "No ad creatives"
// item for the one holding none (1002) and not for the one holding a creative (1001). Off (unset or
// any other value), it makes no creatives call and raises no such item.
func TestLinkedIn_AccountMonitor_NoCreativesBehindFlag(t *testing.T) {
	for _, tc := range []struct {
		flag string
		on   bool
	}{{"true", true}, {"", false}, {"TRUE", false}} {
		t.Run("flag="+tc.flag, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsMonitorCreativesEnabled, tc.flag)
			var mu sync.Mutex
			creativeCalls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.Contains(r.URL.Path, "adAnalytics"):
					_, _ = io.WriteString(w, `{"elements":[]}`)
				case strings.HasSuffix(r.URL.Path, "/creatives"):
					mu.Lock()
					creativeCalls++
					mu.Unlock()
					_, _ = io.WriteString(w, `{"elements":[{"id":"urn:li:sponsoredCreative:9","campaign":"urn:li:sponsoredCampaign:1001"}],"metadata":{}}`)
				default:
					_, _ = io.WriteString(w, `{"elements":[`+
						`{"id":1001,"name":"has a creative","status":"ACTIVE"},`+
						`{"id":1002,"name":"empty","status":"ACTIVE"}],"metadata":{}}`)
				}
			}))
			t.Cleanup(srv.Close)
			d := NewLinkedInDispatcher(&scopedConnReader{
				rows: map[string]*model.Connection{model.SystemProjectID: systemLinkedInRow()},
			}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
			svc := linkedInMonitorService(linkedInMonitorOrchestrator(d, map[string][]model.ProjectCampaignScope{
				"tlf": {liRecorded("1001", "538170226"), liRecorded("1002", "538170226")},
			}))

			got, err := svc.MonitorLinkedinAdsAccount(context.Background(), &conn.MonitorLinkedinAdsAccountPayload{ProjectID: "tlf", Days: 30})
			if err != nil {
				t.Fatalf("MonitorLinkedinAdsAccount: %v", err)
			}
			flagged := map[string]bool{}
			for _, it := range got.ActionItems {
				if it.CampaignID != nil && strings.HasPrefix(it.Issue, "No ad creatives") {
					flagged[*it.CampaignID] = true
					if it.Priority != string(model.MonitorPriorityHigh) {
						t.Errorf("no-creatives item priority = %q, want HIGH", it.Priority)
					}
				}
			}
			if flagged["1002"] != tc.on || flagged["1001"] {
				t.Errorf("no-creatives items for %v, want only 1002 when on (on=%v)", flagged, tc.on)
			}
			mu.Lock()
			defer mu.Unlock()
			if (creativeCalls > 0) != tc.on {
				t.Errorf("creatives calls = %d, want them only when the flag is on (on=%v)", creativeCalls, tc.on)
			}
		})
	}
}
