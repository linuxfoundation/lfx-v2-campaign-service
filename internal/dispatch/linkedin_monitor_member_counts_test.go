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

// #1008, end to end through the dispatcher, the orchestrator and the ConnectionService: with
// LINKEDIN_ADS_MEMBER_METRICS_ENABLED exactly "true" the account monitor makes one member-counts
// call and the row carries new follows and profile clicks; otherwise it makes none and they are
// absent. LinkedIn rejecting the fields (a 400) costs only the two counts: the monitor read
// succeeds with its spend, impressions and engagement.
func TestLinkedIn_AccountMonitor_MemberCountsBehindFlag(t *testing.T) {
	for _, tc := range []struct {
		name     string
		flag     string
		rejected bool
		want     bool
	}{
		{"on", "true", false, true},
		{"off", "", false, false},
		{"not_exactly_true", "TRUE", false, false},
		{"on_rejected", "true", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsMemberMetricsEnabled, tc.flag)
			var mu sync.Mutex
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.Contains(r.URL.Path, "adAnalytics") && strings.Contains(r.URL.RawQuery, "memberFollows"):
					mu.Lock()
					calls++
					mu.Unlock()
					if tc.rejected {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, `{"status":400,"message":"Invalid projection"}`)
						return
					}
					_, _ = io.WriteString(w, `{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:1001"],"memberFollows":7,"memberProfileClicks":21}]}`)
				case strings.Contains(r.URL.Path, "adAnalytics"):
					_, _ = io.WriteString(w, `{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:1001"],"impressions":1500,"clicks":10,"costInLocalCurrency":"5.00","totalEngagements":30}]}`)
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
			c := got.Campaigns[0]
			if c.Impressions != 1500 {
				t.Errorf("impressions = %v, want 1500 whatever the member counts call did", c.Impressions)
			}
			e := c.Engagement
			if e == nil || e.TotalEngagements == nil || *e.TotalEngagements != 30 {
				t.Fatalf("engagement = %+v, want total engagements 30", e)
			}
			has := e.MemberFollows != nil && *e.MemberFollows == 7 && e.MemberProfileClicks != nil && *e.MemberProfileClicks == 21
			if has != tc.want {
				t.Errorf("member follows/profile clicks = %v/%v, want 7/21 = %v", e.MemberFollows, e.MemberProfileClicks, tc.want)
			}
			if !tc.want && (e.MemberFollows != nil || e.MemberProfileClicks != nil) {
				t.Errorf("member counts = %v/%v, want absent, never 0", e.MemberFollows, e.MemberProfileClicks)
			}
			mu.Lock()
			defer mu.Unlock()
			on := tc.flag == "true"
			want := 0
			if on {
				want = 1
			}
			if calls != want {
				t.Errorf("member counts calls = %d, want %d (on=%v)", calls, want, on)
			}
		})
	}
}
