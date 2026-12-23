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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// G15 through Dispatch: googleAdsConfig.excludedContentLabels is refused before the budget while
// GOOGLE_ADS_CONTENT_SUITABILITY_ENABLED is not exactly "true", and with it on reaches the Display
// campaign's criteria as negative contentLabel criteria.

const contentSuitabilityDisplayConfig = `{"googleAdsConfig":{"budget":50,"channel":"display",` +
	`"excludedContentLabels":["TRAGEDY","SOCIAL_ISSUES"]}}`

func TestGoogleAds_ContentSuitabilityGate(t *testing.T) {
	for _, tc := range []struct{ name, env, cfg string }{
		{"unset", unsetEnv, contentSuitabilityDisplayConfig},
		{"false", "false", contentSuitabilityDisplayConfig},
		{"wrong case", "TRUE", contentSuitabilityDisplayConfig},
		// Any non-empty list, on any channel and whatever it holds, so the refusal never depends
		// on the client's checks.
		{"unknown label on search", "", `{"googleAdsConfig":{"budget":50,"excludedContentLabels":["NOPE"]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsContentSuitabilityEnabled, tc.env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(tc.cfg))
			want := `google-ads: excludedContentLabels is disabled on this deployment (GOOGLE_ADS_CONTENT_SUITABILITY_ENABLED is not "true"); ` +
				`omit excludedContentLabels; or ask an operator to set GOOGLE_ADS_CONTENT_SUITABILITY_ENABLED to "true"`
			if err == nil || err.Error() != want {
				t.Fatalf("err = %v, want %q", err, want)
			}
			var pce *preCreateError
			if !errors.As(err, &pce) {
				t.Errorf("error = %v, want a not-created error so the claim is released", err)
			}
			if got := service.DispatchFailureMessage(model.ProviderGoogleAds, err, true); got != want {
				t.Errorf("job message = %q, want the gate's own sentence", got)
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

// An empty list is today's create: no gate, nothing sent.
func TestGoogleAds_ContentSuitabilityEmptyListIsUngated(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsContentSuitabilityEnabled, unsetEnv)
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	cfg := json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"display","excludedContentLabels":[]}}`)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if body := cap.campaignCriteriaWith("contentLabel"); body != nil {
		t.Errorf("an empty list must send no content label criterion, got %s", body)
	}
}

func TestGoogleAds_ContentSuitabilityReachesTheDisplayCampaign(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsContentSuitabilityEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(contentSuitabilityDisplayConfig)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	body := string(cap.campaignCriteriaWith("contentLabel"))
	for _, want := range []string{
		`"negative":true,"contentLabel":{"type":"TRAGEDY"}`,
		`"negative":true,"contentLabel":{"type":"SOCIAL_ISSUES"}`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("campaign criteria = %s, want %s", body, want)
		}
	}
}

// With the gate on, the client's channel fence still holds: Performance Max is refused before
// the budget.
func TestGoogleAds_ContentSuitabilityRefusedOnPerformanceMax(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsContentSuitabilityEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	cfg := json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"performance-max","excludedContentLabels":["TRAGEDY"]}}`)
	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg)
	if err == nil || !strings.Contains(err.Error(), "excludedContentLabels are not supported on PerformanceMax Campaign") {
		t.Fatalf("err = %v, want the Performance Max refusal", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if cap.sawBudget {
		t.Error("the refusal must happen BEFORE the budget mutate")
	}
}
