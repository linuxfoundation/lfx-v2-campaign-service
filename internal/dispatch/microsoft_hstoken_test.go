// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// TestMicrosoft_HSTokenReachesTheFinalURL (#730): the ad's final URL carries the request's
// top-level hsToken as utm_campaign, else the brief's stored token, else the slug; a wrong-typed
// hsToken fails before anything is created.
func TestMicrosoft_HSTokenReachesTheFinalURL(t *testing.T) {
	for _, tc := range []struct {
		name, envelopeToken, briefToken, want string
		wantErr                               bool
	}{
		{name: "no token anywhere: the slug", want: "kubecon-na-2026"},
		{name: "request token", envelopeToken: `"HS-FROM-CONFIG"`, want: "HS-FROM-CONFIG"},
		{name: "brief token only", briefToken: "HS-FROM-BRIEF", want: "HS-FROM-BRIEF"},
		{name: "request token wins over the brief's", envelopeToken: `"HS-FROM-CONFIG"`, briefToken: "HS-FROM-BRIEF", want: "HS-FROM-CONFIG"},
		{name: "encoded request token is sent once-encoded", envelopeToken: `"KubeCon%20NA%202026"`, want: "KubeCon NA 2026"},
		{name: "wrong-typed request token", envelopeToken: `42`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, capture := microsoftAdCopyServers(t)
			d := NewMicrosoftDispatcher(fakeConnReader{conn: activeMicrosoftConn(goodMicrosoftCreds)}, identityEncryptor{}, opts...)
			brief := testBrief()
			if tc.briefToken != "" {
				brief.EventDetails = json.RawMessage(`{"eventName":"KubeCon NA 2026","registrationUrl":"https://events.example/kc","project":"cncf","hsToken":"` + tc.briefToken + `"}`)
			}
			cfg := `{"microsoftConfig":{"budget":50}}`
			if tc.envelopeToken != "" {
				cfg = `{"hsToken":` + tc.envelopeToken + `,"microsoftConfig":{"budget":50}}`
			}
			_, err := d.Dispatch(context.Background(), brief, model.ProviderMicrosoftAds, json.RawMessage(cfg))
			body, calls := capture.snapshot()
			if tc.wantErr {
				if err == nil || !noUpstreamCreate(err) || calls != 0 {
					t.Fatalf("Dispatch err = %v with %d request(s); want a pre-create failure and none", err, calls)
				}
				return
			}
			if err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			var ads struct {
				Ads []struct {
					FinalUrls []string `json:"FinalUrls"`
				} `json:"Ads"`
			}
			if err := json.Unmarshal([]byte(body), &ads); err != nil || len(ads.Ads) != 1 || len(ads.Ads[0].FinalUrls) != 1 {
				t.Fatalf("AddAds body %q (err %v); want one ad with one final URL", body, err)
			}
			u, err := url.Parse(ads.Ads[0].FinalUrls[0])
			if err != nil {
				t.Fatalf("final URL %q: %v", ads.Ads[0].FinalUrls[0], err)
			}
			if got := u.Query().Get("utm_campaign"); got != tc.want {
				t.Errorf("utm_campaign = %q, want %q (final URL %s)", got, tc.want, u)
			}
		})
	}
}
