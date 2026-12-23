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

// C14 (#1100) through Dispatch and PreflightCreate: excludedIpAddresses and
// excludedMobileAppCategories are each refused before the budget while their own flag is not
// exactly "true", and with it on reach the campaign criteria as negatives.

func TestGoogleAds_IPAndAppCategoryExclusionGates(t *testing.T) {
	for _, g := range []struct{ field, env, cfg string }{
		{"excludedIpAddresses", constants.EnvGoogleAdsIPExclusionsEnabled,
			`{"googleAdsConfig":{"budget":50,"channel":"display","excludedIpAddresses":["203.0.113.7"]}}`},
		{"excludedMobileAppCategories", constants.EnvGoogleAdsAppCategoryExclusionsEnabled,
			`{"googleAdsConfig":{"budget":50,"channel":"display","excludedMobileAppCategories":["60008"]}}`},
	} {
		for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
			t.Run(g.field+"/env="+env, func(t *testing.T) {
				setGateEnv(t, g.env, env)
				opts, cap := targetingServers(t)
				d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
				camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(g.cfg))
				if err == nil || !strings.Contains(err.Error(), g.field+" is disabled") || !strings.Contains(err.Error(), g.env) {
					t.Fatalf("err = %v, want the refusal naming %s", err, g.env)
				}
				var pce *preCreateError
				if !errors.As(err, &pce) {
					t.Errorf("error = %v, want a not-created error so the claim is released", err)
				}
				if camp != nil {
					t.Errorf("nothing may be created for a refused input, got %+v", camp)
				}
				cap.mu.Lock()
				sawBudget := cap.sawBudget
				cap.mu.Unlock()
				if sawBudget {
					t.Error("the refusal must happen BEFORE the budget mutate")
				}
				perr := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, json.RawMessage(g.cfg))
				if !errors.Is(perr, domain.ErrCreateConfigInvalid) || !strings.Contains(perr.Error(), g.field+" is disabled") {
					t.Errorf("PreflightCreate = %v, want the synchronous refusal", perr)
				}
			})
		}
	}
}

// With both flags on they reach the Display campaign criteria as negatives.
func TestGoogleAds_IPAndAppCategoryExclusionsReachTheCampaign(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsIPExclusionsEnabled, "true")
	setGateEnv(t, constants.EnvGoogleAdsAppCategoryExclusionsEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	cfg := `{"googleAdsConfig":{"budget":50,"channel":"display","excludedIpAddresses":["203.0.113.7"],"excludedMobileAppCategories":["60008"]}}`
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(cfg)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	var body string
	for _, b := range cap.campaignCriteria {
		body += string(b)
	}
	for _, want := range []string{
		`"negative":true,"ipBlock":{"ipAddress":"203.0.113.7"}`,
		`"negative":true,"mobileAppCategory":{"mobileAppCategoryConstant":"mobileAppCategoryConstants/60008"}`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("campaign criteria = %s, want %s", body, want)
		}
	}
}

// PreflightCreate refuses a list of the wrong shape before any job, whatever the flag says.
func TestGoogleAds_IPAndAppCategoryExclusionShape(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsIPExclusionsEnabled, "true")
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{})
	raw := `{"googleAdsConfig":{"budget":50,"channel":"search","excludedIpAddresses":"203.0.113.7"}}`
	if err := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, json.RawMessage(raw)); !errors.Is(err, domain.ErrCreateConfigInvalid) ||
		!strings.Contains(err.Error(), "excludedIpAddresses must be a list of strings") {
		t.Errorf("PreflightCreate = %v, want the shape refusal", err)
	}
}
