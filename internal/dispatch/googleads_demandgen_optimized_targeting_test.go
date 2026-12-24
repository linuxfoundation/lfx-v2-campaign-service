// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// C16 (#1106) through Dispatch: demandGenOptimizedTargeting true is refused before the budget
// while GOOGLE_ADS_DEMAND_GEN_OPTIMIZED_TARGETING_ENABLED is not exactly "true", and with it on
// reaches every Demand Gen ad group create.

const demandGenOptimizedTargetingConfig = `{"googleAdsConfig":{"budget":50,"channel":"demand-gen","demandGenOptimizedTargeting":true}}`

func TestGoogleAds_DemandGenOptimizedTargetingGate(t *testing.T) {
	for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
		t.Run("env="+env, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsDemandGenOptimizedTargetingEnabled, env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(demandGenOptimizedTargetingConfig))
			if err == nil || !strings.Contains(err.Error(), constants.EnvGoogleAdsDemandGenOptimizedTargetingEnabled+` is not "true"`) {
				t.Fatalf("err = %v, want the gate naming its flag", err)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if cap.sawBudget {
				t.Error("the refusal must happen BEFORE the budget mutate")
			}
		})
	}
	// false asks for nothing, so it passes the gate with the flag off.
	setGateEnv(t, constants.EnvGoogleAdsDemandGenOptimizedTargetingEnabled, unsetEnv)
	opts, _ := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	cfg := json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"demand-gen","demandGenOptimizedTargeting":false}}`)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg); err != nil {
		t.Errorf("false with the flag off: %v", err)
	}
}

func TestGoogleAds_DemandGenOptimizedTargetingReachesTheAdGroup(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsDemandGenOptimizedTargetingEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(demandGenOptimizedTargetingConfig)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.adGroups) == 0 {
		t.Fatal("no ad group create was sent")
	}
	for _, g := range cap.adGroups {
		if !strings.Contains(string(g), `"optimizedTargetingEnabled":true`) {
			t.Errorf("ad group create = %s, want optimizedTargetingEnabled true", g)
		}
	}
}
