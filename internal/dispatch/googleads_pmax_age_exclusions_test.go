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

// C10 (#1010): age exclusions on Performance Max behind GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED.

var pmaxAges = []string{"18-24", "65+"}

// Anything but exactly "true" keeps PMax refusing age exclusions before the budget.
func TestGoogleAds_PMaxAgeExclusionsGate(t *testing.T) {
	for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
		t.Run("env="+env, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsPMaxAgeExclusionsEnabled, env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds,
				pmaxSignalsConfig(t, "performance-max", map[string]any{"excludedAgeRanges": pmaxAges}))
			if err == nil || !strings.Contains(err.Error(), "GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED is off") {
				t.Fatalf("err = %v, want the refusal naming the flag", err)
			}
			if camp != nil {
				t.Errorf("nothing may be created for a refused input, got %+v", camp)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if cap.sawBudget || len(cap.campaigns) != 0 {
				t.Error("the refusal must happen before any request, the budget included")
			}
		})
	}
}

// With the flag on the age ranges reach the PMax campaign as negative ageRange criteria.
func TestGoogleAds_PMaxAgeExclusionsReachTheAPI(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsPMaxAgeExclusionsEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds,
		pmaxSignalsConfig(t, "performance-max", map[string]any{"excludedAgeRanges": pmaxAges})); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	body := string(cap.campaignCriteriaWith("ageRange"))
	for _, want := range []string{`"ageRange":{"type":"AGE_RANGE_18_24"}`, `"ageRange":{"type":"AGE_RANGE_65_UP"}`,
		`"negative":true`, `"campaign":"customers/1234567890/campaigns/222"`} {
		if !strings.Contains(body, want) {
			t.Errorf("campaignCriteria = %q, want it to contain %s", body, want)
		}
	}
}

// Gender stays refused on PMax with the age flag on (its probe is listed on #1010).
func TestGoogleAds_PMaxGenderExclusionsStayRefused(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsPMaxAgeExclusionsEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds,
		pmaxSignalsConfig(t, "performance-max", map[string]any{"excludedGenders": []string{"MALE"}}))
	if err == nil || !strings.Contains(err.Error(), "gender exclusions are not supported on") {
		t.Fatalf("err = %v, want the gender refusal", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if cap.sawBudget {
		t.Error("the gender refusal landed after the budget")
	}
}
