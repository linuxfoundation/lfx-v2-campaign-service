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

// C25 (#1088): Display placement, topic and keyword targeting behind
// GOOGLE_ADS_DISPLAY_CONTENT_TARGETING_ENABLED.

const displayContentConfig = `{"googleAdsConfig":{"budget":50,"channel":"display","displayPlacements":["cncf.io"],"displayTopics":["topicConstants/5"],"displayKeywords":["kubernetes"]}}`

// Anything but exactly "true" refuses the fields before the budget.
func TestGoogleAds_DisplayContentTargetingGateOffRefuses(t *testing.T) {
	for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
		t.Run("env="+env, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsDisplayContentTargetingEnabled, env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(displayContentConfig))
			if err == nil || !strings.Contains(err.Error(), "GOOGLE_ADS_DISPLAY_CONTENT_TARGETING_ENABLED") {
				t.Fatalf("err = %v, want the refusal naming the flag", err)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if cap.sawBudget || len(cap.campaigns) != 0 {
				t.Error("refused content targeting reached Google; the refusal must land before the budget")
			}
		})
	}
}

// With the flag on, all three lists reach the ad group's criteria mutate.
func TestGoogleAds_DisplayContentTargetingReachesTheAdGroup(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsDisplayContentTargetingEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(displayContentConfig)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.adGroupCriteria) != 1 {
		t.Fatalf("adGroupCriteria mutates = %d, want 1", len(cap.adGroupCriteria))
	}
	body := string(cap.adGroupCriteria[0])
	for _, want := range []string{`"placement":{"url":"cncf.io"}`, `"topic":{"topicConstant":"topicConstants/5"}`, `"keyword":{"text":"kubernetes","matchType":"BROAD"}`} {
		if !strings.Contains(body, want) {
			t.Errorf("criteria mutate lacks %s: %s", want, body)
		}
	}
}
