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

// C26 (#1091): affinity, in-market and custom segments on Search behind
// GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED.

const searchSegmentsConfig = `{"googleAdsConfig":{"budget":50,"keywords":[{"text":"cloud native","matchType":"PHRASE"}],` +
	`"audienceSegments":["customers/1234567890/userLists/11","customers/1234567890/userInterests/80432","customers/1234567890/customAudiences/22"]}}`

// Anything but exactly "true" refuses the new kinds before the budget, as before C26.
func TestGoogleAds_SearchSegmentsGateOffRefuses(t *testing.T) {
	for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
		t.Run("env="+env, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsSearchSegmentsEnabled, env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(searchSegmentsConfig))
			if err == nil || !strings.Contains(err.Error(), "GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED") {
				t.Fatalf("err = %v, want the refusal naming the flag", err)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if cap.sawBudget || len(cap.campaigns) != 0 {
				t.Error("refused segments reached Google; the refusal must land before the budget")
			}
		})
	}
}

// With the flag on, each segment goes in its own arm, observed (AUDIENCE bidOnly true).
func TestGoogleAds_SearchSegmentsReachTheAdGroup(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsSearchSegmentsEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(searchSegmentsConfig)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.adGroupCriteria) != 1 {
		t.Fatalf("adGroupCriteria mutates = %d, want 1", len(cap.adGroupCriteria))
	}
	body := string(cap.adGroupCriteria[0])
	for _, want := range []string{
		`"userList":{"userList":"customers/1234567890/userLists/11"}`,
		`"userInterest":{"userInterestCategory":"customers/1234567890/userInterests/80432"}`,
		`"customAudience":{"customAudience":"customers/1234567890/customAudiences/22"}`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("criteria mutate lacks %s: %s", want, body)
		}
	}
	if len(cap.adGroups) != 1 || !strings.Contains(string(cap.adGroups[0]), `{"targetingDimension":"AUDIENCE","bidOnly":true}`) {
		t.Errorf("ad group create = %q, want AUDIENCE observation", cap.adGroups)
	}
}
