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
		{"demandGenChannels null", unsetEnv, constants.EnvGoogleAdsDemandGenChannelsEnabled,
			`{"googleAdsConfig":{"budget":50,"demandGenChannels":null}}`, ""},
		// A value that is not a list is refused for its shape, gate on or off, not with the
		// gate's "disabled" message (#971).
		{"demandGenChannels string, gate off", unsetEnv, constants.EnvGoogleAdsDemandGenChannelsEnabled,
			`{"googleAdsConfig":{"budget":50,"demandGenChannels":"GMAIL"}}`, "demandGenChannels must be a list"},
		{"demandGenChannels object, gate off", unsetEnv, constants.EnvGoogleAdsDemandGenChannelsEnabled,
			`{"googleAdsConfig":{"budget":50,"demandGenChannels":{"GMAIL":true}}}`, "demandGenChannels must be a list"},
		{"demandGenChannels number, gate on", "true", constants.EnvGoogleAdsDemandGenChannelsEnabled,
			`{"googleAdsConfig":{"budget":50,"demandGenChannels":7}}`, "demandGenChannels must be a list"},
		{"demandGenChannels wrong-typed entries, gate off", unsetEnv, constants.EnvGoogleAdsDemandGenChannelsEnabled,
			`{"googleAdsConfig":{"budget":50,"demandGenChannels":[7]}}`, "demandGenChannels is disabled"},
		// An unrelated wrong-typed field before the gated list must not skip the gate (#967 review).
		{"demandGenChannels after a wrong-typed creative", unsetEnv, constants.EnvGoogleAdsDemandGenChannelsEnabled,
			`{"googleAdsConfig":{"budget":50,"channel":"demand-gen","demandGenAdGroups":[{"name":"G","creative":{"marketingImages":[42]}}],"demandGenChannels":["GMAIL"]}}`,
			"demandGenChannels is disabled"},
		{"excludedContentLabels gate off", unsetEnv, constants.EnvGoogleAdsContentSuitabilityEnabled,
			`{"googleAdsConfig":{"budget":50,"channel":"display","excludedContentLabels":["TRAGEDY"]}}`,
			"excludedContentLabels is disabled"},
		{"excludedContentLabels after a wrong-typed creative", unsetEnv, constants.EnvGoogleAdsContentSuitabilityEnabled,
			`{"googleAdsConfig":{"budget":50,"channel":"demand-gen","demandGenAdGroups":[{"name":"G","creative":{"marketingImages":[42]}}],"excludedContentLabels":["TRAGEDY"]}}`,
			"excludedContentLabels is disabled"},
		{"excludedContentLabels string", unsetEnv, constants.EnvGoogleAdsContentSuitabilityEnabled,
			`{"googleAdsConfig":{"budget":50,"channel":"display","excludedContentLabels":"TRAGEDY"}}`, "excludedContentLabels must be a list"},
		{"excludedContentLabels object, gate on", "true", constants.EnvGoogleAdsContentSuitabilityEnabled,
			`{"googleAdsConfig":{"budget":50,"channel":"display","excludedContentLabels":{"TRAGEDY":true}}}`, "excludedContentLabels must be a list"},
		{"excludedContentLabels empty list", unsetEnv, constants.EnvGoogleAdsContentSuitabilityEnabled,
			`{"googleAdsConfig":{"budget":50,"channel":"display","excludedContentLabels":[]}}`, ""},
		{"excludedContentLabels gate on", "true", constants.EnvGoogleAdsContentSuitabilityEnabled,
			`{"googleAdsConfig":{"budget":50,"channel":"display","excludedContentLabels":["TRAGEDY"]}}`, ""},
		{"combinedAudiences gate off", unsetEnv, constants.EnvGoogleAdsCombinedAudiencesEnabled,
			`{"googleAdsConfig":{"budget":50,"channel":"display","combinedAudiences":["customers/1/combinedAudiences/2"]}}`,
			"(combinedAudiences) is disabled"},
		// A malformed entry before it must not hide a later group's list.
		{"displayAdGroups combinedAudiences gate off", unsetEnv, constants.EnvGoogleAdsCombinedAudiencesEnabled,
			`{"googleAdsConfig":{"budget":50,"channel":"display","displayAdGroups":[{"name":"a","combinedAudiences":7},{"name":"b","combinedAudiences":["x"]}]}}`,
			"(displayAdGroups entry 2 combinedAudiences) is disabled"},
		{"combinedAudiences empty lists", unsetEnv, constants.EnvGoogleAdsCombinedAudiencesEnabled,
			`{"googleAdsConfig":{"budget":50,"channel":"display","combinedAudiences":[],"displayAdGroups":[{"name":"a","combinedAudiences":[]}]}}`, ""},
		{"combinedAudiences gate on", "true", constants.EnvGoogleAdsCombinedAudiencesEnabled,
			`{"googleAdsConfig":{"budget":50,"channel":"display","combinedAudiences":["customers/1/combinedAudiences/2"]}}`, ""},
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
			msg, ok := domain.AsPreflightRefusal(err)
			if !ok {
				t.Fatalf("PreflightCreate = %v, want a preflight refusal", err)
			}
			// A gate refusal names its flag; a shape refusal (#971) does not mention a gate.
			if gate := strings.Contains(tc.want, "disabled"); gate != strings.Contains(msg, tc.key) {
				t.Errorf("refusal = %q, naming %s = %v, want %v", msg, tc.key, !gate, gate)
			}
		})
	}
}
