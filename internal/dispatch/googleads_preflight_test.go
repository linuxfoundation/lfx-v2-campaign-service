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

// The synchronous half of the Google deployment gates: PreflightCreate answers 400
// (ErrCreateConfigInvalid) before any job exists, and is not applicable otherwise.
func TestGoogleAds_PreflightCreate(t *testing.T) {
	for _, tc := range []struct {
		name, env, key, cfg, want string
	}{
		{"demandGenChannels gate off", unsetEnv, constants.EnvGoogleAdsDemandGenChannelsEnabled,
			demandGenChannelsConfig, "demandGenChannels is disabled"},
		{"demandGenChannels empty list, gate off", "", constants.EnvGoogleAdsDemandGenChannelsEnabled,
			`{"googleAdsConfig":{"budget":50,"demandGenChannels":[]}}`, "demandGenChannels is disabled"},
		{"demandGenChannels gate on", "true", constants.EnvGoogleAdsDemandGenChannelsEnabled,
			demandGenChannelsConfig, ""},
		{"demandGenChannels absent", unsetEnv, constants.EnvGoogleAdsDemandGenChannelsEnabled,
			`{"googleAdsConfig":{"budget":50,"channel":"demand-gen"}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setGateEnv(t, tc.key, tc.env)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{})
			err := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, json.RawMessage(tc.cfg))
			if tc.want == "" {
				if !errors.Is(err, domain.ErrPreflightNotApplicable) {
					t.Fatalf("PreflightCreate = %v, want ErrPreflightNotApplicable", err)
				}
				return
			}
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("PreflightCreate = %v, want ErrCreateConfigInvalid containing %q", err, tc.want)
			}
			if msg, ok := domain.AsPreflightRefusal(err); !ok || !strings.Contains(msg, tc.key) {
				t.Errorf("refusal = %q (%v), want a preflight refusal naming %s", msg, ok, tc.key)
			}
		})
	}
}
