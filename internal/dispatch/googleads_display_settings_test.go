// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// #829 and #830 through Dispatch, against the fake Google Ads server: a Display config's age
// and gender exclusions reach the ad group's criteria mutate and not the campaign's, and
// displayOptimizedTargeting reaches the ad group create.
func TestGoogleAds_DisplayExclusionsAndOptimizedTargetingReachTheAdGroup(t *testing.T) {
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	cfg := json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"display","languages":["en"],
		"excludedAgeRanges":["18-24"],"excludedGenders":["MALE"],"displayOptimizedTargeting":true}}`)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.adGroups) != 1 || !strings.Contains(string(cap.adGroups[0]), `"optimizedTargetingEnabled":true`) {
		t.Errorf("ad group creates = %s, want optimizedTargetingEnabled true", cap.adGroups)
	}
	for _, body := range cap.campaignCriteria {
		if strings.Contains(string(body), "ageRange") || strings.Contains(string(body), "gender") {
			t.Errorf("campaign criteria mutate carries a demographic: %s", body)
		}
	}
	var found bool
	for _, body := range cap.adGroupCriteria {
		b := string(body)
		if strings.Contains(b, `"negative":true,"ageRange":{"type":"AGE_RANGE_18_24"}`) && strings.Contains(b, `"negative":true,"gender":{"type":"MALE"}`) {
			found = true
		}
	}
	if !found {
		t.Errorf("ad group criteria mutates = %s, want the negative age range and gender", cap.adGroupCriteria)
	}
}
