// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/utm"
)

// TestGoogleAds_HSTokenReachesTheFinalURL (#736): the ad's final URL carries the request's
// top-level hsToken as utm_campaign, else the brief's stored token, else the slug, and a
// wrong-typed hsToken fails before anything is created. Every final URL also carries the
// campaign's own name as utm_term and events-<slug>-conv as utm_content.
func TestGoogleAds_HSTokenReachesTheFinalURL(t *testing.T) {
	for _, tc := range []struct {
		name, envelopeToken, briefToken, want, wantRaw string
		wantErr                                        bool
	}{
		{name: "no token anywhere: the slug", want: "kubecon-na-2026"},
		{name: "request token", envelopeToken: `"HS-FROM-CONFIG"`, want: "HS-FROM-CONFIG"},
		{name: "brief token only", briefToken: "HS-FROM-BRIEF", want: "HS-FROM-BRIEF"},
		{name: "request token wins over the brief's", envelopeToken: `"HS-FROM-CONFIG"`, briefToken: "HS-FROM-BRIEF", want: "HS-FROM-CONFIG"},
		{
			name:          "encoded request token is sent once-encoded",
			envelopeToken: `"52245355-Open%20Source%20Summit%20Europe%202027"`,
			want:          "52245355-Open Source Summit Europe 2027",
			wantRaw:       "utm_campaign=52245355-Open%20Source%20Summit%20Europe%202027",
		},
		{name: "wrong-typed request token", envelopeToken: `42`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var campaignBody []byte
			opts, capture := googleAdsServers(t,
				func(w http.ResponseWriter, _ *http.Request) {
					_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaignBudgets/111"}]}`)
				},
				func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					mu.Lock()
					campaignBody = body
					mu.Unlock()
					_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaigns/222"}]}`)
				},
			)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			brief := testBrief()
			if tc.briefToken != "" {
				brief.EventDetails = json.RawMessage(`{"eventName":"KubeCon NA 2026","registrationUrl":"https://events.example/kc","project":"cncf","hsToken":"` + tc.briefToken + `"}`)
			}
			cfg := `{"googleAdsConfig":{"budget":50}}`
			if tc.envelopeToken != "" {
				cfg = `{"hsToken":` + tc.envelopeToken + `,"googleAdsConfig":{"budget":50}}`
			}
			_, err := d.Dispatch(context.Background(), brief, model.ProviderGoogleAds, json.RawMessage(cfg))

			capture.mu.Lock()
			adBody := string(capture.adGroupAdBody)
			sawAPI := capture.sawAPI
			capture.mu.Unlock()
			mu.Lock()
			campBody := campaignBody
			mu.Unlock()
			if tc.wantErr {
				if err == nil || !noUpstreamCreate(err) || campBody != nil {
					t.Fatalf("Dispatch err = %v (campaign create sent: %v, API reached: %v); want a pre-create failure", err, campBody != nil, sawAPI)
				}
				return
			}
			if err != nil {
				t.Fatalf("Dispatch: %v", err)
			}

			var ad struct {
				Operations []struct {
					Create struct {
						Ad struct {
							FinalUrls []string `json:"finalUrls"`
						} `json:"ad"`
					} `json:"create"`
				} `json:"operations"`
			}
			if err := json.Unmarshal([]byte(adBody), &ad); err != nil || len(ad.Operations) != 1 || len(ad.Operations[0].Create.Ad.FinalUrls) != 1 {
				t.Fatalf("adGroupAds:mutate body %q (err %v); want one ad with one final URL", adBody, err)
			}
			raw := ad.Operations[0].Create.Ad.FinalUrls[0]
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatalf("final URL %q: %v", raw, err)
			}
			q := u.Query()
			if got := q.Get("utm_campaign"); got != tc.want {
				t.Errorf("utm_campaign = %q, want %q (final URL %s)", got, tc.want, raw)
			}
			if tc.wantRaw != "" && !strings.Contains(u.RawQuery, tc.wantRaw) {
				t.Errorf("final URL %s; want %q in its query, the token encoded once", raw, tc.wantRaw)
			}
			if got := q.Get("utm_content"); got != "events-kubecon-na-2026-conv" {
				t.Errorf("utm_content = %q, want events-kubecon-na-2026-conv", got)
			}

			var camp struct {
				Operations []struct {
					Create struct {
						Name string `json:"name"`
					} `json:"create"`
				} `json:"operations"`
			}
			if err := json.Unmarshal(campBody, &camp); err != nil || len(camp.Operations) != 1 || camp.Operations[0].Create.Name == "" {
				t.Fatalf("campaigns:mutate body %q (err %v); want one named campaign", campBody, err)
			}
			if got, want := q.Get("utm_term"), utm.CampaignNameTerm(camp.Operations[0].Create.Name); got != want {
				t.Errorf("utm_term = %q, want the campaign name as a term %q", got, want)
			}
		})
	}
}
