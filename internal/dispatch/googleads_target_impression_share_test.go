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

// C27 (#1093): target impression share on Search behind GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED.

const targetImpressionShareConfig = `{"googleAdsConfig":{"budget":50,"biddingStrategy":"target-impression-share","impressionShareLocation":"top-of-page","impressionSharePercent":65,"maxCpcBidLimit":2}}`

// Anything but exactly "true" keeps the strategy refused before the budget.
func TestGoogleAds_TargetImpressionShareGateOffRefuses(t *testing.T) {
	for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
		t.Run("env="+env, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsTargetImpressionShareEnabled, env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(targetImpressionShareConfig))
			if err == nil || !strings.Contains(err.Error(), "GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED") {
				t.Fatalf("err = %v, want the refusal naming the flag", err)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if cap.sawBudget || len(cap.campaigns) != 0 {
				t.Error("a refused strategy reached Google; the refusal must land before the budget")
			}
		})
	}
}

// With the flag on, the three config fields reach the campaign create as targetImpressionShare.
func TestGoogleAds_TargetImpressionShareReachesTheCampaign(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsTargetImpressionShareEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(targetImpressionShareConfig)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	want := `"targetImpressionShare":{"location":"TOP_OF_PAGE","locationFractionMicros":650000,"cpcBidCeilingMicros":2000000}`
	if len(cap.campaigns) != 1 || !strings.Contains(string(cap.campaigns[0]), want) || strings.Contains(string(cap.campaigns[0]), "manualCpc") {
		t.Fatalf("campaign create = %q, want only %s", cap.campaigns, want)
	}
}
