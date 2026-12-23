// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// C8 (#1002): target ROAS on Demand Gen behind GOOGLE_ADS_DG_TARGET_ROAS_ENABLED.

const dgTargetROASConfig = `{"googleAdsConfig":{"budget":50,"channel":"demand-gen","biddingStrategy":"target-roas","targetRoas":4}}`

// Anything but exactly "true" keeps Demand Gen refusing a target ROAS before any create mutate.
func TestGoogleAds_DGTargetROASGateOffRefuses(t *testing.T) {
	for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
		t.Run("env="+env, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsDGTargetROASEnabled, env)
			opts, cap := servingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(dgTargetROASConfig))
			if err == nil || !strings.Contains(err.Error(), "GOOGLE_ADS_DG_TARGET_ROAS_ENABLED") {
				t.Fatalf("err = %v, want the Demand Gen target ROAS refusal naming the flag", err)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if len(cap.budget) != 0 || len(cap.campaign) != 0 {
				t.Errorf("a refused target ROAS reached Google (budget=%q, campaign=%q); the refusal must land before the budget", cap.budget, cap.campaign)
			}
		})
	}
}

// With the flag on the Demand Gen create carries the standalone targetRoas and no folded form.
func TestGoogleAds_DGTargetROASReachesTheCreate(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsDGTargetROASEnabled, "true")
	opts, cap := servingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(dgTargetROASConfig)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	cop := servingCreate(t, cap.campaign)
	tr, ok := cop["targetRoas"].(map[string]any)
	if !ok || tr["targetRoas"] != float64(4) {
		t.Fatalf("targetRoas = %#v, want the standalone {targetRoas: 4} (create=%v)", cop["targetRoas"], cop)
	}
	if _, folded := cop["maximizeConversionValue"]; folded {
		t.Errorf("the create also carries maximizeConversionValue: %v", cop)
	}
	if cop["advertisingChannelType"] != "DEMAND_GEN" {
		t.Errorf("advertisingChannelType = %v, want DEMAND_GEN", cop["advertisingChannelType"])
	}
}

func dgMaxValueRow() map[string]any {
	return map[string]any{"status": "PAUSED", "advertisingChannelType": "DEMAND_GEN", "biddingStrategyType": "MAXIMIZE_CONVERSION_VALUE"}
}

// The live bid strategy change shares the set: with the flag on a Demand Gen campaign switches to
// target-roas with one mutate carrying the standalone targetRoas and its mask, and the read lists
// it as allowed.
func TestWriteBidStrategy_DemandGenTargetROAS(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsBidStrategyUpdateEnabled, "true")
	setGateEnv(t, constants.EnvGoogleAdsDGTargetROASEnabled, "true")
	d, mutates := gBidStrategyDispatcherAfter(t, dgMaxValueRow(), map[string]any{
		"status": "PAUSED", "advertisingChannelType": "DEMAND_GEN", "biddingStrategyType": "TARGET_ROAS",
		"targetRoas": map[string]any{"targetRoas": 4.0},
	}, 0)
	read, err := d.ReadBidStrategy(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign())
	if err != nil {
		t.Fatalf("ReadBidStrategy: %v", err)
	}
	if !strings.Contains(strings.Join(read.AllowedStrategies, ","), "target-roas") {
		t.Errorf("allowed = %v, want target-roas listed on Demand Gen with the flag on", read.AllowedStrategies)
	}
	got, err := d.WriteBidStrategy(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.BidStrategyChange{Strategy: "target-roas", TargetROAS: 4})
	if err != nil {
		t.Fatalf("WriteBidStrategy: %v", err)
	}
	if got.Strategy != "target-roas" || got.TargetROAS != 4 || got.GoogleType != "TARGET_ROAS" {
		t.Fatalf("got %+v, want the re-read target-roas 4", got)
	}
	m := mutates()
	if len(m) != 1 {
		t.Fatalf("mutates = %d, want 1", len(m))
	}
	if !strings.Contains(m[0], `"updateMask":"target_roas.target_roas"`) || !strings.Contains(m[0], `"targetRoas":{"targetRoas":4}`) ||
		strings.Contains(m[0], "maximizeConversionValue") {
		t.Fatalf("mutate body = %s, want only the standalone targetRoas under its mask", m[0])
	}
}

// With the flag off the live change refuses target ROAS on Demand Gen before Google.
func TestWriteBidStrategy_DemandGenTargetROASFlagOff(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsBidStrategyUpdateEnabled, "true")
	setGateEnv(t, constants.EnvGoogleAdsDGTargetROASEnabled, unsetEnv)
	d, mutates := gBidStrategyDispatcher(t, dgMaxValueRow(), 0)
	_, err := d.WriteBidStrategy(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.BidStrategyChange{Strategy: "target-roas", TargetROAS: 4})
	if !errors.Is(err, domain.ErrBidStrategyRejected) {
		t.Fatalf("err = %v, want ErrBidStrategyRejected", err)
	}
	if len(mutates()) != 0 {
		t.Fatal("a mutate was sent for a refused strategy")
	}
}
