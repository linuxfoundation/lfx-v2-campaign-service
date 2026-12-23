// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// TestLinkedIn_CampaignGroupIDPreflight pins the synchronous 400s for linkedInConfig.campaignGroupId
// (#1066): any value while the flag is not exactly "true", a non-string, and a value that is not a
// group id or URN. null and "" read as omitted.
func TestLinkedIn_CampaignGroupIDPreflight(t *testing.T) {
	d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct {
		name, flag, extra, want string
	}{
		{"omitted, flag off", "", "", ""},
		{"null, flag off", "", `"campaignGroupId":null`, ""},
		{"empty, flag off", "", `"campaignGroupId":""`, ""},
		{"set, flag off", "", `"campaignGroupId":"555"`, "linkedInConfig.campaignGroupId disabled on this deployment (LINKEDIN_ADS_CAMPAIGN_GROUP_SELECTION_ENABLED"},
		{"flag not exactly true", "TRUE", `"campaignGroupId":"555"`, "disabled on this deployment"},
		{"id, flag on", "true", `"campaignGroupId":"555"`, ""},
		{"urn, flag on", "true", `"campaignGroupId":"urn:li:sponsoredCampaignGroup:555"`, ""},
		{"a campaign urn", "true", `"campaignGroupId":"urn:li:sponsoredCampaign:555"`, "linkedInConfig.campaignGroupId \"urn:li:sponsoredCampaign:555\": must be a campaign group id"},
		{"a number, flag off", "", `"campaignGroupId":555`, "linkedInConfig.campaignGroupId: must be a string"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsCampaignGroupSelectionEnabled, tc.flag)
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, linkedInDeliveryConfig(tc.extra))
			if tc.want == "" {
				if !errors.Is(err, domain.ErrPreflightNotApplicable) {
					t.Fatalf("PreflightCreate = %v, want not applicable", err)
				}
				return
			}
			msg, pre := domain.AsPreflightRefusal(err)
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !pre || !strings.Contains(msg, tc.want) {
				t.Fatalf("PreflightCreate = %v, want a pre-flight 400 containing %q", err, tc.want)
			}
		})
	}
}

// TestLinkedIn_CampaignGroupIDRefusedInDispatch drives the refusals through Dispatch, the path a
// job takes: nothing may reach LinkedIn.
func TestLinkedIn_CampaignGroupIDRefusedInDispatch(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra string }{
		{"flag off", "", `"campaignGroupId":"555"`},
		{"mistyped", "true", `"campaignGroupId":555`},
		{"malformed", "true", `"campaignGroupId":"group-1"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsCampaignGroupSelectionEnabled, tc.flag)
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
			defer srv.Close()
			d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))

			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, linkedInDeliveryConfig(tc.extra))
			var nuc interface{ NoUpstreamCreate() bool }
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
				t.Fatalf("Dispatch = %v, want a not-created config refusal", err)
			}
			if n := calls.Load(); n != 0 {
				t.Errorf("%d LinkedIn requests for a refused create", n)
			}
		})
	}
}

// TestLinkedIn_CampaignGroupIDReachesTheCampaign pins the path end to end: omitted finds or creates
// the event's group as before, and a chosen group (named by URN) is read and used, never created,
// with the bare id stored on the row's config snapshot.
func TestLinkedIn_CampaignGroupIDReachesTheCampaign(t *testing.T) {
	for _, tc := range []struct {
		name, extra, wantGroup string
		wantCreate             bool
	}{
		{"omitted", "", "urn:li:sponsoredCampaignGroup:100", true},
		{"chosen", `"campaignGroupId":"urn:li:sponsoredCampaignGroup:555"`, "urn:li:sponsoredCampaignGroup:555", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsCampaignGroupSelectionEnabled, "true")
			var mu sync.Mutex
			var campaignGroup string
			groupCreates := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					if strings.HasSuffix(r.URL.Path, "/adAccounts/123456789/adCampaignGroups/555") {
						_, _ = io.WriteString(w, `{"id":555,"account":"urn:li:sponsoredAccount:123456789","name":"Always on","status":"ACTIVE","runSchedule":{"start":1000}}`)
						return
					}
					_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`)
					return
				}
				switch {
				case strings.Contains(r.URL.Path, "adCampaignGroups"):
					groupCreates++
					_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCampaignGroup:100"}`)
				case strings.Contains(r.URL.Path, "adCampaigns"):
					b, _ := io.ReadAll(r.Body)
					var body map[string]any
					_ = json.Unmarshal(b, &body)
					campaignGroup, _ = body["campaignGroup"].(string)
					w.Header().Set("x-restli-id", "urn:li:sponsoredCampaign:200")
					_, _ = io.WriteString(w, `{}`)
				case strings.Contains(r.URL.Path, "posts"):
					_, _ = io.WriteString(w, `{"id":"urn:li:share:300"}`)
				case strings.Contains(r.URL.Path, "creatives"):
					_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCreative:400"}`)
				default:
					http.Error(w, "unexpected path "+r.URL.Path, http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			clock := func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }
			d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
				linkedin.WithBaseURL(srv.URL), linkedin.WithClock(clock))

			// A real brief id (a uuid): a chosen group's campaign name ends with its short id.
			brief := testBrief()
			brief.ID = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
			camp, err := d.Dispatch(context.Background(), brief, model.ProviderLinkedInAds, linkedInDeliveryConfig(tc.extra))
			if err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if campaignGroup != tc.wantGroup || (groupCreates > 0) != tc.wantCreate {
				t.Errorf("campaignGroup = %q, group creates = %d; want %q, create %v", campaignGroup, groupCreates, tc.wantGroup, tc.wantCreate)
			}
			snap := string(camp.ConfigSnapshot)
			if tc.wantCreate == strings.Contains(snap, `"campaignGroupId":"555"`) {
				t.Errorf("config snapshot = %s", snap)
			}
		})
	}
}
