// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

type fakeMetaConversionsReader struct {
	err   error
	calls int
}

func (f *fakeMetaConversionsReader) ReadAccountConversions(context.Context, string, string, string) (map[string]float64, error) {
	f.calls++
	return map[string]float64{"111": 2}, f.err
}

func TestReadMetaMonitorConversions_Gate(t *testing.T) {
	for _, tc := range []struct {
		name, flag string
		left       time.Duration
		err        error
		wantCalls  int
		wantRead   bool
	}{
		{"unset", "", time.Minute, nil, 0, false},
		{"not exactly true", "TRUE", time.Minute, nil, 0, false},
		{"on", "true", time.Minute, nil, 1, true},
		{"on but failed", "true", time.Minute, errors.New("graph said no"), 1, false},
		{"too little time left", "true", 3 * time.Second, nil, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvMetaMonitorConversionsEnabled, tc.flag)
			ctx, cancel := context.WithTimeout(context.Background(), tc.left)
			defer cancel()
			f := &fakeMetaConversionsReader{err: tc.err}
			got := readMetaMonitorConversions(ctx, f, "proj-1", "act_777", "2026-12-01", "2026-12-29")
			if f.calls != tc.wantCalls || (got != nil) != tc.wantRead {
				t.Fatalf("calls = %d, read = %v; want %d, %v", f.calls, got != nil, tc.wantCalls, tc.wantRead)
			}
		})
	}
}

// End to end against a fake Graph API: 111 is optimized for a lead event, 222 for clicks, and 333 is
// a campaign the list does not return, which only the account's totals carry.
func TestMeta_AccountMonitor_Conversions(t *testing.T) {
	for _, tc := range []struct {
		name, flag string
		adSets     int
		want       bool
	}{
		{"on", "true", http.StatusOK, true},
		{"off", "", http.StatusOK, false},
		{"on but the ad sets fail", "true", http.StatusForbidden, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvMetaMonitorConversionsEnabled, tc.flag)
			var deliveryRange, countRange atomic.Value
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fields := r.URL.Query().Get("fields")
				switch {
				case strings.HasSuffix(r.URL.Path, "/campaigns"):
					_, _ = w.Write([]byte(`{"data":[{"id":"111","name":"a","status":"ACTIVE","daily_budget":"1000"},{"id":"222","name":"b","status":"ACTIVE","daily_budget":"1000"}],"paging":{}}`))
				case strings.HasSuffix(r.URL.Path, "/adsets"):
					w.WriteHeader(tc.adSets)
					_, _ = w.Write([]byte(`{"data":[` +
						`{"id":"11","campaign_id":"111","account_id":"777","optimization_goal":"OFFSITE_CONVERSIONS","promoted_object":{"pixel_id":"1","custom_event_type":"LEAD"}},` +
						`{"id":"22","campaign_id":"222","account_id":"777","optimization_goal":"LINK_CLICKS"},` +
						`{"id":"33","campaign_id":"333","account_id":"777","optimization_goal":"LEAD_GENERATION"}],"paging":{}}`))
				case strings.HasSuffix(r.URL.Path, "/insights") && strings.Contains(fields, "actions"):
					countRange.Store(r.URL.Query().Get("time_range"))
					_, _ = w.Write([]byte(`{"data":[{"campaign_id":"111","actions":[{"action_type":"offsite_conversion.fb_pixel_lead","value":"4"}]},` +
						`{"campaign_id":"333","actions":[{"action_type":"onsite_conversion.lead_grouped","value":"6"}]}],"paging":{}}`))
				case strings.HasSuffix(r.URL.Path, "/insights"):
					deliveryRange.Store(r.URL.Query().Get("time_range"))
					_, _ = w.Write([]byte(`{"data":[{"campaign_id":"111","impressions":"10","clicks":"1","spend":"5"}],"paging":{}}`))
				default: // the account currency read
					_, _ = w.Write([]byte(`{"currency":"USD","id":"act_777"}`))
				}
			}))
			t.Cleanup(srv.Close)
			reader := &scopedConnReader{rows: map[string]*model.Connection{model.SystemProjectID: systemMetaConnFor("act_777")}}
			d := NewMetaDispatcher(reader, identityEncryptor{}, meta.WithBaseURL(srv.URL))

			read, err := d.ReadAccountMonitor(context.Background(), model.SystemProjectID, model.ProviderMetaAds, "act_777", 30)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			a, b, total := read.Rows[0].Conversions, read.Rows[1].Conversions, read.AccountTotals.Conversions
			if !tc.want {
				if a != nil || b != nil || total != nil {
					t.Fatalf("conversions = %v, %v, total %v; want none", a, b, total)
				}
				return
			}
			if a == nil || *a != 4 || b != nil || total == nil || *total != 10 {
				t.Fatalf("conversions = %v, %v, total %v; want 4, none, 10", a, b, total)
			}
			if got, want := countRange.Load(), deliveryRange.Load(); got == nil || got == "" || got != want {
				t.Fatalf("counted over %v, spend covers %v", got, want)
			}
		})
	}
}
