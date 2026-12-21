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

// G34 through Dispatch: googleAdsConfig's tracking fields are refused before the budget while
// GOOGLE_ADS_TRACKING_ENABLED is not exactly "true", and with it on reach the campaign create.

const trackingSearchConfig = `{"googleAdsConfig":{"budget":50,` +
	`"trackingUrlTemplate":"{lpurl}?src={_src}","finalUrlSuffix":"ref=lfx",` +
	`"urlCustomParameters":[{"key":"src","value":"kubecon"}]}}`

func TestGoogleAds_TrackingGate(t *testing.T) {
	for _, tc := range []struct{ name, env, cfg string }{
		{"unset", unsetEnv, trackingSearchConfig},
		{"wrong case", "TRUE", trackingSearchConfig},
		{"suffix only", "false", `{"googleAdsConfig":{"budget":50,"finalUrlSuffix":"ref=lfx"}}`},
		// An empty list still names the field, so the refusal never depends on the client's checks.
		{"empty parameter list", "", `{"googleAdsConfig":{"budget":50,"urlCustomParameters":[]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsTrackingEnabled, tc.env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(tc.cfg))
			if err == nil || !strings.Contains(err.Error(), `(GOOGLE_ADS_TRACKING_ENABLED is not "true")`) {
				t.Fatalf("err = %v, want the tracking gate's refusal", err)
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
			if cap.sawBudget {
				t.Error("the refusal must happen BEFORE the budget mutate")
			}
		})
	}
}

func TestGoogleAds_TrackingReachesTheCampaign(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsTrackingEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(trackingSearchConfig)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	want := `"trackingUrlTemplate":"{lpurl}?src={_src}","finalUrlSuffix":"ref=lfx","urlCustomParameters":[{"key":"src","value":"kubecon"}]`
	if len(cap.campaigns) != 1 || !strings.Contains(string(cap.campaigns[0]), want) {
		t.Errorf("campaign creates = %s, want %s", cap.campaigns, want)
	}
}

// With the gate on, a suffix repeating a utm_ key LFX sets is refused before the budget.
func TestGoogleAds_TrackingRefusesLFXUTMKey(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsTrackingEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	cfg := json.RawMessage(`{"googleAdsConfig":{"budget":50,"finalUrlSuffix":"utm_source=x"}}`)
	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg)
	if err == nil || !strings.Contains(err.Error(), "finalUrlSuffix must not set utm_source") {
		t.Fatalf("err = %v, want the utm_source refusal", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if cap.sawBudget {
		t.Error("the refusal must happen BEFORE the budget mutate")
	}
}
