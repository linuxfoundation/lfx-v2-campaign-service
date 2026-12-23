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

// C28 (#974): user interests, life events and detailed demographics in the Demand Gen
// demographic Audience, behind GOOGLE_ADS_DG_AUDIENCE_SEGMENTS_ENABLED.

const dgAudienceSegmentsConfig = `{"googleAdsConfig":{"budget":50,"channel":"demand-gen","demandGenDemographics":{` +
	`"userInterests":["customers/1234567890/userInterests/80432"],"lifeEvents":["customers/1234567890/lifeEvents/22"],` +
	`"detailedDemographics":["customers/1234567890/detailedDemographics/31"]}}}`

// Off, the three are refused before the Audience or the budget. They are Google reference data,
// so the account-resource gate (GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED) is not what refuses them.
func TestGoogleAds_DGAudienceSegmentsGateOffRefuses(t *testing.T) {
	for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
		t.Run("env="+env, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsDemographicTargetingEnabled, "true")
			setGateEnv(t, constants.EnvGoogleAdsDemandGenAudienceEnabled, unsetEnv)
			setGateEnv(t, constants.EnvGoogleAdsDGAudienceSegmentsEnabled, env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(dgAudienceSegmentsConfig))
			if err == nil || !strings.Contains(err.Error(), "GOOGLE_ADS_DG_AUDIENCE_SEGMENTS_ENABLED") {
				t.Fatalf("err = %v, want the refusal naming the flag", err)
			}
			assertNothingCreated(t, cap, camp)
		})
	}
}

// On, every list reaches the Audience create as its own arm.
func TestGoogleAds_DGAudienceSegmentsReachTheAudience(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsDemographicTargetingEnabled, "true")
	setGateEnv(t, constants.EnvGoogleAdsDGAudienceSegmentsEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(dgAudienceSegmentsConfig)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.audiences) != 1 {
		t.Fatalf("got %d audiences:mutate, want 1", len(cap.audiences))
	}
	for _, want := range []string{
		`{"userInterest":{"userInterestCategory":"customers/1234567890/userInterests/80432"}}`,
		`{"lifeEvent":{"lifeEvent":"customers/1234567890/lifeEvents/22"}}`,
		`{"detailedDemographic":{"detailedDemographic":"customers/1234567890/detailedDemographics/31"}}`,
	} {
		if !strings.Contains(string(cap.audiences[0]), want) {
			t.Errorf("audience create = %s, want %s", cap.audiences[0], want)
		}
	}
}

// A demandGenAdGroups entry's demographics map the three lists too.
func TestGoogleAds_DGAudienceSegmentsMapOnAGroup(t *testing.T) {
	var cfg googleAdsConfig
	raw := json.RawMessage(`{"googleAdsConfig":{"demandGenAdGroups":[{"name":"A","demographics":{"userInterests":["u"],"lifeEvents":["l"],"detailedDemographics":["d"]}}]}}`)
	if err := unmarshalPlatformConfig(raw, "googleAdsConfig", &cfg); err != nil {
		t.Fatal(err)
	}
	g := googleAdsDemandGenAdGroups(cfg.DemandGenAdGroups)
	if len(g) != 1 || g[0].Demographics == nil || len(g[0].Demographics.UserInterests) != 1 || len(g[0].Demographics.LifeEvents) != 1 || len(g[0].Demographics.DetailedDemographics) != 1 {
		t.Errorf("group demographics = %+v, want the three lists mapped", g)
	}
}
