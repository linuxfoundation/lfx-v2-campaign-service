// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// C15 (#1102) through Dispatch: each Performance Max extension type is refused before the budget
// while its own flag is not exactly "true", and with it on is linked at the campaign level.
func TestGoogleAds_PMaxExtraAssetFlags(t *testing.T) {
	call := map[string]any{"callExtensions": []map[string]any{{"countryCode": "US", "phoneNumber": "+1 415 555 0100"}}}
	for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
		t.Run("env="+env, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsPMaxCallAssetsEnabled, env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, pmaxSignalsConfig(t, "performance-max", call))
			if err == nil || !strings.Contains(err.Error(), constants.EnvGoogleAdsPMaxCallAssetsEnabled) {
				t.Fatalf("err = %v, want the refusal naming the flag", err)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if cap.sawBudget {
				t.Error("the refusal must happen BEFORE the budget mutate")
			}
		})
	}

	setGateEnv(t, constants.EnvGoogleAdsPMaxCallAssetsEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, pmaxSignalsConfig(t, "performance-max", call)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if links := string(cap.campaignAssets); !strings.Contains(links, `"fieldType":"CALL"`) {
		t.Errorf("campaignAssets body = %s, want the call asset linked", links)
	}
}

// The client names its flags by string (it does not import pkg/constants); they must be the
// dispatcher's constants exactly.
func TestGoogleAds_PMaxExtraAssetFlagNamesMatch(t *testing.T) {
	for _, env := range []string{
		constants.EnvGoogleAdsPMaxCallAssetsEnabled, constants.EnvGoogleAdsPMaxPromotionAssetsEnabled,
		constants.EnvGoogleAdsPMaxPriceAssetsEnabled, constants.EnvGoogleAdsPMaxLeadFormAssetsEnabled,
	} {
		setGateEnv(t, env, unsetEnv)
	}
	for field, env := range map[string]string{
		"promotions": constants.EnvGoogleAdsPMaxPromotionAssetsEnabled,
		"prices":     constants.EnvGoogleAdsPMaxPriceAssetsEnabled,
		"leadForms":  constants.EnvGoogleAdsPMaxLeadFormAssetsEnabled,
	} {
		opts, _ := targetingServers(t)
		d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
		cfg := pmaxSignalsConfig(t, "performance-max", map[string]any{field: []map[string]any{{}}})
		if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg); err == nil || !strings.Contains(err.Error(), env) {
			t.Errorf("%s: err = %v, want the refusal naming %s", field, err, env)
		}
	}
}
