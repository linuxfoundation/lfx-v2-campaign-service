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

// G14 through Dispatch: googleAdsConfig.demandGenChannels is refused before the budget while
// GOOGLE_ADS_DEMAND_GEN_CHANNELS_ENABLED is not exactly "true", and with it on reaches the
// Demand Gen ad group create as channelControls.

const demandGenChannelsConfig = `{"googleAdsConfig":{"budget":50,"channel":"demand-gen",` +
	`"demandGenChannels":["YOUTUBE_SHORTS","DISCOVER"]}}`

func TestGoogleAds_DemandGenChannelsGate(t *testing.T) {
	for _, tc := range []struct{ name, env, cfg string }{
		{"unset", unsetEnv, demandGenChannelsConfig},
		{"wrong case", "TRUE", demandGenChannelsConfig},
		// Any list at all, on any channel, so the refusal never depends on the client's checks.
		{"empty list on search", "", `{"googleAdsConfig":{"budget":50,"demandGenChannels":[]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsDemandGenChannelsEnabled, tc.env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(tc.cfg))
			want := `google-ads: demandGenChannels is disabled on this deployment (GOOGLE_ADS_DEMAND_GEN_CHANNELS_ENABLED is not "true"); ` +
				`omit demandGenChannels; or ask an operator to set GOOGLE_ADS_DEMAND_GEN_CHANNELS_ENABLED to "true"`
			if err == nil || err.Error() != want {
				t.Fatalf("err = %v, want %q", err, want)
			}
			var pce *preCreateError
			if !errors.As(err, &pce) {
				t.Errorf("error = %v, want a not-created error so the claim is released", err)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if cap.sawBudget {
				t.Error("the refusal must happen BEFORE the budget mutate")
			}
		})
	}
}

func TestGoogleAds_DemandGenChannelsReachTheAdGroup(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsDemandGenChannelsEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(demandGenChannelsConfig))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if step := "Demand Gen channels: YOUTUBE_SHORTS, DISCOVER"; !strings.Contains(string(camp.Result), step) {
		t.Errorf("result %s, want the step %q", camp.Result, step)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	want := `"demandGenAdGroupSettings":{"channelControls":{"selectedChannels":{"youtubeInStream":false,` +
		`"youtubeInFeed":false,"youtubeShorts":true,"discover":true,"gmail":false,"display":false}}}`
	if len(cap.adGroups) != 1 || !strings.Contains(string(cap.adGroups[0]), want) {
		t.Errorf("ad group creates = %s, want %s", cap.adGroups, want)
	}
}
