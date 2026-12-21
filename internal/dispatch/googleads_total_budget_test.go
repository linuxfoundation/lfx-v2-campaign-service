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

// G16 through Dispatch: googleAdsConfig.lifetimeBudget is refused before the budget while
// GOOGLE_ADS_TOTAL_BUDGET_ENABLED is not exactly "true", and with it on creates the campaign and
// records the budget as lifetime.

const totalBudgetSearchConfig = `{"googleAdsConfig":{"budget":500,"lifetimeBudget":true,` +
	`"startDate":"2027-01-01","endDate":"2027-01-31"}}`

func TestGoogleAds_TotalBudgetGate(t *testing.T) {
	for _, tc := range []struct{ name, env, cfg string }{
		{"unset", unsetEnv, totalBudgetSearchConfig},
		{"false", "false", totalBudgetSearchConfig},
		{"wrong case", "TRUE", totalBudgetSearchConfig},
		// On any channel, so the refusal never depends on the client's checks.
		{"on display", "", `{"googleAdsConfig":{"budget":50,"channel":"display","lifetimeBudget":true}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsTotalBudgetEnabled, tc.env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(tc.cfg))
			want := `google-ads: lifetimeBudget is disabled on this deployment (GOOGLE_ADS_TOTAL_BUDGET_ENABLED is not "true"); ` +
				`omit lifetimeBudget; or ask an operator to set GOOGLE_ADS_TOTAL_BUDGET_ENABLED to "true"`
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

func TestGoogleAds_TotalBudgetRecordedAsLifetime(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsTotalBudgetEnabled, "true")
	opts, _ := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(totalBudgetSearchConfig))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if camp.BudgetType == nil || *camp.BudgetType != model.BudgetLifetime {
		t.Errorf("budget type = %v, want lifetime", camp.BudgetType)
	}
	if !strings.Contains(string(camp.Result), "500.00 total for the flight") {
		t.Errorf("result = %s, want the total budget step", camp.Result)
	}
}

// With the gate on, the client's channel fence still holds: Display is refused before the budget.
func TestGoogleAds_TotalBudgetRefusedOnDisplay(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsTotalBudgetEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	cfg := json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"display","lifetimeBudget":true,` +
		`"startDate":"2027-01-01","endDate":"2027-01-31"}}`)
	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg)
	if err == nil || !strings.Contains(err.Error(), "lifetimeBudget is not supported on") {
		t.Fatalf("err = %v, want the Display refusal", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if cap.sawBudget {
		t.Error("the refusal must happen BEFORE the budget mutate")
	}
}

// The adoption path records the budget type the request asked for, as the create path does.
func TestGoogleAds_TotalBudgetRecordedOnAdoption(t *testing.T) {
	var cfg googleAdsConfig
	if err := json.Unmarshal([]byte(`{"budget":500,"lifetimeBudget":true,"startDate":"2027-01-01","endDate":"2027-01-31"}`), &cfg); err != nil {
		t.Fatal(err)
	}
	camp := campaignFromGoogleAdsAdoption(context.Background(), "222", "LFX | Search", "1234567890", "LF", cfg)
	if camp.BudgetType == nil || *camp.BudgetType != model.BudgetLifetime {
		t.Errorf("budget type = %v, want lifetime", camp.BudgetType)
	}
}
