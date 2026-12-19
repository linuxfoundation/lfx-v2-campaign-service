// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// G12 (#916): googleAdsConfig.headlineCountdown, behind GOOGLE_ADS_COUNTDOWN_ENABLED.

const countdownConfig = `{"googleAdsConfig":{
	"budget":50,
	"headlines":["KubeCon NA","Register now","Cloud native"],
	"headlineCountdown":{"eventStartDate":"2099-03-10","text":"Opens in {COUNTDOWN}","daysBefore":7,"global":true}
}}`

// Anything but exactly "true" refuses any headlineCountdown, `{}` included, before any request.
func TestGoogleAds_CountdownGate(t *testing.T) {
	cases := []struct{ name, env, cfg string }{
		{"unset", unsetEnv, countdownConfig},
		{"false", "false", countdownConfig},
		{"wrong case", "TRUE", countdownConfig},
		{"empty object", "", `{"googleAdsConfig":{"budget":50,"headlineCountdown":{}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsCountdownEnabled, tc.env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(tc.cfg))
			if err == nil || !strings.Contains(err.Error(), "headlineCountdown is disabled on this deployment") {
				t.Fatalf("err = %v, want the gate refusal", err)
			}
			var pce *preCreateError
			if !errors.As(err, &pce) {
				t.Errorf("error = %v, want a not-created error so the claim is released", err)
			}
			if camp != nil {
				t.Errorf("nothing may be created for a refused input, got %+v", camp)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if cap.sawBudget || len(cap.campaigns) != 0 {
				t.Error("the refusal must happen before any request, the budget included")
			}
		})
	}
}

// With the gate on, the countdown reaches the ad create as Google's customizer tag. A mapper that
// dropped a field would send a different tag, or none, with no error.
func TestGoogleAds_CountdownReachesTheAPI(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsCountdownEnabled, "true")
	opts, cap := servingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(countdownConfig)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if want := `{"text":"Opens in {GLOBAL_COUNTDOWN(2099-03-10 00:00:00,7)}"}`; !strings.Contains(string(cap.adGroupAd), want) {
		t.Errorf("ad body = %s, want it to contain %s", cap.adGroupAd, want)
	}
}
