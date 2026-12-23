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

// LinkedIn creative rotation (#963). linkedInDeliveryConfig (linkedin_delivery_options_test.go)
// is a valid single-image create with the given extra linkedInConfig fields.

// TestLinkedIn_CreativeSelectionPreflight pins the synchronous 400s: a value while the flag is off
// (any value but exactly "true"), a non-string value, and a value LinkedIn does not document.
// null and "" read as omitted.
func TestLinkedIn_CreativeSelectionPreflight(t *testing.T) {
	d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct {
		name, flag string
		extra      string
		want       string // "" = not applicable (accepted)
	}{
		{"omitted, flag off", "", "", ""},
		{"null reads as omitted, flag off", "", `"creativeSelection":null`, ""},
		{"empty reads as omitted, flag off", "", `"creativeSelection":""`, ""},
		{"round robin, flag off", "", `"creativeSelection":"ROUND_ROBIN"`, "linkedInConfig.creativeSelection disabled on this deployment (LINKEDIN_ADS_CREATIVE_ROTATION_ENABLED"},
		{"flag not exactly true", "TRUE", `"creativeSelection":"OPTIMIZED"`, "disabled on this deployment"},
		{"round robin, flag on", "true", `"creativeSelection":"ROUND_ROBIN"`, ""},
		{"optimized, flag on", "true", `"creativeSelection":"OPTIMIZED"`, ""},
		{"unknown value", "true", `"creativeSelection":"round_robin"`, `creativeSelection "round_robin": must be OPTIMIZED or ROUND_ROBIN`},
		{"a number, flag off", "", `"creativeSelection":1`, "linkedInConfig.creativeSelection: must be"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsCreativeRotationEnabled, tc.flag)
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

// TestLinkedIn_CreativeSelectionRefusedInDispatch drives the refusals through Dispatch, the path a
// job takes: nothing may reach LinkedIn.
func TestLinkedIn_CreativeSelectionRefusedInDispatch(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra string }{
		{"flag off", "", `"creativeSelection":"ROUND_ROBIN"`},
		{"mistyped", "true", `"creativeSelection":true`},
		{"unknown value", "true", `"creativeSelection":"EVENLY"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsCreativeRotationEnabled, tc.flag)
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

// TestLinkedIn_CreativeSelectionReachesTheCampaign pins the wire end to end: omitted sends no
// creativeSelection (today's body), and a chosen value is sent as given.
func TestLinkedIn_CreativeSelectionReachesTheCampaign(t *testing.T) {
	for _, tc := range []struct{ name, extra, want string }{
		{"omitted", "", ""},
		{"round robin", `"creativeSelection":"ROUND_ROBIN"`, "ROUND_ROBIN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsCreativeRotationEnabled, "true")
			var mu sync.Mutex
			var campaignBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`)
					return
				}
				switch {
				case strings.Contains(r.URL.Path, "adCampaignGroups"):
					_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCampaignGroup:100"}`)
				case strings.Contains(r.URL.Path, "adCampaigns"):
					b, _ := io.ReadAll(r.Body)
					mu.Lock()
					_ = json.Unmarshal(b, &campaignBody)
					mu.Unlock()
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

			if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, linkedInDeliveryConfig(tc.extra)); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			got, present := campaignBody["creativeSelection"]
			if tc.want == "" {
				if present {
					t.Errorf("creativeSelection = %v, want the key absent", got)
				}
			} else if got != tc.want {
				t.Errorf("creativeSelection = %v (present %v), want %q", got, present, tc.want)
			}
		})
	}
}
