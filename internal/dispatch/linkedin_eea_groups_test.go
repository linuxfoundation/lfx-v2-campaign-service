// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
)

const liEEARefusal = `{"status":400,"code":"TARGETING_EEA_GEO_FOR_FACET_NOT_ALLOWED","message":"Facet urn:li:adTargetingFacet:groups cannot be used when inclusively targeting European Economic Area geos: [101282230]."}`

// linkedInGermanyConfig is a profile create targeting Germany with a profile carrying groups:
// the 30 Nov 2026 Confidential Computing Summit shape (#696).
func linkedInGermanyConfig() json.RawMessage {
	return json.RawMessage(`{"linkedInConfig":{"budgetUsd":100,
		"startDate":"2099-01-01","endDate":"2099-02-01",
		"geoTargets":[{"label":"Germany","urn":"urn:li:geo:101282230"}],
		"targetingProfile":"cloud-native",
		"targetingProfiles":[{"id":"cloud-native","label":"Cloud Native","skills":["urn:li:skill:1"],"groups":["urn:li:group:100"]}],
		"variants":[{"introText":"Join us — it's great and long enough","headline":"Summit 2099"}]
	}}`)
}

// TestLinkedIn_EEAGroupsRefusal drives #696 through Dispatch: a create refused for groups beside
// an EEA geo is created on the resend without groups and its stored steps say so, and a create
// that stays refused logs LinkedIn's error code — never its message.
//
// slog.SetDefault is process-global, so the cases run in sequence and the default is restored.
func TestLinkedIn_EEAGroupsRefusal(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })

	cases := []struct {
		name     string
		resend   string // the answer to the second campaign POST; "" for a 201
		wantErr  bool
		wantCode string
	}{
		{name: "resend without groups creates", resend: ""},
		{name: "refused resend logs the code", resend: `{"status":400,"code":"FIELD_VALUE_TOO_LOW","message":"secret-ish echo"}`, wantErr: true, wantCode: "FIELD_VALUE_TOO_LOW"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))

			var mu sync.Mutex
			var posts []string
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
					n := len(posts)
					posts = append(posts, string(b))
					mu.Unlock()
					if n == 0 {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, liEEARefusal)
						return
					}
					if tc.resend != "" {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, tc.resend)
						return
					}
					w.Header().Set("x-restli-id", "urn:li:sponsoredCampaign:200")
					_, _ = io.WriteString(w, `{}`)
				case strings.Contains(r.URL.Path, "posts"):
					_, _ = io.WriteString(w, `{"id":"urn:li:share:300"}`)
				case strings.Contains(r.URL.Path, "creatives"):
					_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCreative:400"}`)
				default:
					http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
				}
			}))
			defer srv.Close()
			clock := func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }
			d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
				linkedin.WithBaseURL(srv.URL), linkedin.WithClock(clock))

			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, linkedInGermanyConfig())
			if (err != nil) != tc.wantErr {
				t.Fatalf("Dispatch err = %v, wantErr %v", err, tc.wantErr)
			}
			mu.Lock()
			got := append([]string(nil), posts...)
			mu.Unlock()
			if len(got) != 2 || !strings.Contains(got[0], "adTargetingFacet:groups") || strings.Contains(got[1], "adTargetingFacet:groups") {
				t.Fatalf("campaign POSTs = %q, want one with groups then one without", got)
			}
			logs := buf.String()
			if tc.wantCode == "" {
				// The stored result's steps are the only record that the campaign went out with a
				// broader audience than its profile names.
				if camp == nil || !strings.Contains(string(camp.Result), "TARGETING_EEA_GEO_FOR_FACET_NOT_ALLOWED") {
					t.Errorf("result steps do not record the resend without groups: %v", camp)
				}
				if strings.Contains(logs, "linkedin create request refused") {
					t.Errorf("a create that succeeded logged a refusal: %s", logs)
				}
				return
			}
			if !strings.Contains(logs, "linkedin_error_code="+tc.wantCode) || !strings.Contains(logs, "upstream_status=400") {
				t.Errorf("refusal log lacks the code or status: %s", logs)
			}
			if !strings.Contains(logs, "project_id=cncf") || !strings.Contains(logs, "brief_id=brief-1") {
				t.Errorf("refusal log does not name its project and brief: %s", logs)
			}
			if strings.Contains(logs, "secret-ish echo") {
				t.Errorf("refusal log repeated LinkedIn's message: %s", logs)
			}
		})
	}
}
