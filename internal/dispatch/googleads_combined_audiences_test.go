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

// #972 through Dispatch: googleAdsConfig.combinedAudiences (and a displayAdGroups entry's) is
// refused before the budget while GOOGLE_ADS_COMBINED_AUDIENCES_ENABLED is not exactly "true",
// and with it on reaches the Display ad group's criteria as combinedAudience criteria.

const combinedAudiencesDisplayConfig = `{"googleAdsConfig":{"budget":50,"channel":"display",` +
	`"combinedAudiences":["customers/1234567890/combinedAudiences/44"]}}`

func TestGoogleAds_CombinedAudiencesGate(t *testing.T) {
	for _, tc := range []struct{ name, env, cfg, fields string }{
		{"unset", unsetEnv, combinedAudiencesDisplayConfig, "combinedAudiences"},
		{"wrong case", "TRUE", combinedAudiencesDisplayConfig, "combinedAudiences"},
		// Any non-empty list, on any channel and whatever it holds.
		{"search, blank entry", "", `{"googleAdsConfig":{"budget":50,"combinedAudiences":[" "]}}`, "combinedAudiences"},
		{"display ad group entry", "false",
			`{"googleAdsConfig":{"budget":50,"channel":"display","displayAdGroups":[{"name":"a"},{"name":"b","combinedAudiences":["x"]}]}}`,
			"displayAdGroups entry 2 combinedAudiences"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsCombinedAudiencesEnabled, tc.env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(tc.cfg))
			want := `google-ads: Display combined audience targeting (` + tc.fields + `) is disabled on this deployment ` +
				`(GOOGLE_ADS_COMBINED_AUDIENCES_ENABLED is not "true"); omit ` + tc.fields +
				`; or ask an operator to set GOOGLE_ADS_COMBINED_AUDIENCES_ENABLED to "true"`
			if err == nil || err.Error() != want {
				t.Fatalf("err = %v, want %q", err, want)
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

func TestGoogleAds_CombinedAudiencesReachTheDisplayAdGroup(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsCombinedAudiencesEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(combinedAudiencesDisplayConfig)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.adGroupCriteria) != 1 {
		t.Fatalf("got %d adGroupCriteria mutates, want 1", len(cap.adGroupCriteria))
	}
	want := `"combinedAudience":{"combinedAudience":"customers/1234567890/combinedAudiences/44"}`
	if !strings.Contains(string(cap.adGroupCriteria[0]), want) {
		t.Errorf("audience mutate = %s, want %s", cap.adGroupCriteria[0], want)
	}
}
