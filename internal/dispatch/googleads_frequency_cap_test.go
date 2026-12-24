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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// G13 through Dispatch: googleAdsConfig.frequencyCap is refused before the budget while
// GOOGLE_ADS_FREQUENCY_CAP_ENABLED is not exactly "true", and with it on reaches the Display
// campaign create as frequencyCaps.

const frequencyCapDisplayConfig = `{"googleAdsConfig":{"budget":50,"channel":"display",` +
	`"frequencyCap":{"impressions":3,"timeUnit":"day"}}}`

func TestGoogleAds_FrequencyCapGate(t *testing.T) {
	for _, tc := range []struct{ name, env, cfg string }{
		{"unset", unsetEnv, frequencyCapDisplayConfig},
		{"false", "false", frequencyCapDisplayConfig},
		{"wrong case", "TRUE", frequencyCapDisplayConfig},
		// Any object at all, on any channel, so the refusal never depends on the client's checks.
		{"empty object", "", `{"googleAdsConfig":{"budget":50,"channel":"display","frequencyCap":{}}}`},
		{"on search", "", `{"googleAdsConfig":{"budget":50,"frequencyCap":{"impressions":3,"timeUnit":"day"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsFrequencyCapEnabled, tc.env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(tc.cfg))
			want := `google-ads: frequencyCap is disabled on this deployment (GOOGLE_ADS_FREQUENCY_CAP_ENABLED is not "true"); ` +
				`omit frequencyCap; or ask an operator to set GOOGLE_ADS_FREQUENCY_CAP_ENABLED to "true"`
			if err == nil || err.Error() != want {
				t.Fatalf("err = %v, want %q", err, want)
			}
			var pce *preCreateError
			if !errors.As(err, &pce) {
				t.Errorf("error = %v, want a not-created error so the claim is released", err)
			}
			if got := service.DispatchFailureMessage(model.ProviderGoogleAds, err, true); got != want {
				t.Errorf("job message = %q, want the gate's own sentence", got)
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

func TestGoogleAds_FrequencyCapReachesTheDisplayCampaign(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsFrequencyCapEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(frequencyCapDisplayConfig)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	want := `"frequencyCaps":[{"key":{"level":"CAMPAIGN","eventType":"IMPRESSION","timeUnit":"DAY","timeLength":1},"cap":3}]`
	if len(cap.campaigns) != 1 || !strings.Contains(string(cap.campaigns[0]), want) {
		t.Errorf("campaign creates = %s, want %s", cap.campaigns, want)
	}
}

// With the G13 gate on, a Demand Gen cap is refused before the budget until its own C16 flag
// (#1106) is exactly "true", naming that flag.
func TestGoogleAds_FrequencyCapRefusedOnDemandGen(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsFrequencyCapEnabled, "true")
	for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
		t.Run("env="+env, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsDemandGenFrequencyCapEnabled, env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			cfg := json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"demand-gen","frequencyCap":{"impressions":3,"timeUnit":"day"}}}`)
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg)
			if err == nil || !strings.Contains(err.Error(), constants.EnvGoogleAdsDemandGenFrequencyCapEnabled+` is not "true"`) {
				t.Fatalf("err = %v, want the Demand Gen refusal naming its flag", err)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if cap.sawBudget {
				t.Error("the refusal must happen BEFORE the budget mutate")
			}
		})
	}
}

// With both flags on, the cap reaches the Demand Gen campaign create; the C16 flag alone does not
// lift the G13 gate.
func TestGoogleAds_FrequencyCapReachesTheDemandGenCampaign(t *testing.T) {
	cfg := json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"demand-gen","frequencyCap":{"impressions":3,"timeUnit":"day"}}}`)
	setGateEnv(t, constants.EnvGoogleAdsDemandGenFrequencyCapEnabled, "true")
	setGateEnv(t, constants.EnvGoogleAdsFrequencyCapEnabled, unsetEnv)
	opts, _ := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg); err == nil ||
		!strings.Contains(err.Error(), constants.EnvGoogleAdsFrequencyCapEnabled) {
		t.Fatalf("G13 gate off: err = %v, want the G13 refusal", err)
	}

	setGateEnv(t, constants.EnvGoogleAdsFrequencyCapEnabled, "true")
	opts, cap := targetingServers(t)
	d = NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	want := `"frequencyCaps":[{"key":{"level":"CAMPAIGN","eventType":"IMPRESSION","timeUnit":"DAY","timeLength":1},"cap":3}]`
	if len(cap.campaigns) != 1 || !strings.Contains(string(cap.campaigns[0]), want) {
		t.Errorf("campaign creates = %s, want %s", cap.campaigns, want)
	}
}
