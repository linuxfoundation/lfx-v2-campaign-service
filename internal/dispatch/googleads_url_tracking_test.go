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

// G34 through Dispatch: googleAdsConfig's tracking fields are refused before the budget while
// GOOGLE_ADS_TRACKING_ENABLED is not exactly "true", and with it on reach the campaign create.

const trackingSearchConfig = `{"googleAdsConfig":{"budget":50,` +
	`"trackingUrlTemplate":"{lpurl}?src={_src}","finalUrlSuffix":"ref=lfx",` +
	`"urlCustomParameters":[{"key":"src","value":"kubecon"}]}}`

func TestGoogleAds_TrackingGate(t *testing.T) {
	for _, tc := range []struct{ name, env, cfg string }{
		{"unset", unsetEnv, trackingSearchConfig},
		{"wrong case", "TRUE", trackingSearchConfig},
		{"suffix only", "false", `{"googleAdsConfig":{"budget":50,"finalUrlSuffix":"ref=lfx"}}`},
		// An empty list still names the field, so the refusal never depends on the client's checks.
		{"empty parameter list", "", `{"googleAdsConfig":{"budget":50,"urlCustomParameters":[]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsTrackingEnabled, tc.env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(tc.cfg))
			if err == nil || !strings.Contains(err.Error(), `(GOOGLE_ADS_TRACKING_ENABLED is not "true")`) {
				t.Fatalf("err = %v, want the tracking gate's refusal", err)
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

func TestGoogleAds_TrackingReachesTheCampaign(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsTrackingEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(trackingSearchConfig)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	want := `"trackingUrlTemplate":"{lpurl}?src={_src}","finalUrlSuffix":"ref=lfx","urlCustomParameters":[{"key":"src","value":"kubecon"}]`
	if len(cap.campaigns) != 1 || !strings.Contains(string(cap.campaigns[0]), want) {
		t.Errorf("campaign creates = %s, want %s", cap.campaigns, want)
	}
}

// With the gate on, a suffix repeating a utm_ key LFX sets is refused before the budget.
func TestGoogleAds_TrackingRefusesLFXUTMKey(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsTrackingEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	cfg := json.RawMessage(`{"googleAdsConfig":{"budget":50,"finalUrlSuffix":"utm_source=x"}}`)
	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg)
	if err == nil || !strings.Contains(err.Error(), "finalUrlSuffix must not set utm_source") {
		t.Fatalf("err = %v, want the utm_source refusal", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if cap.sawBudget {
		t.Error("the refusal must happen BEFORE the budget mutate")
	}
}

// config_snapshot is unencrypted: the tracking keeps its shape and drops every value a token
// could ride in, alone as well as beside other sanitized fields, while the config sent to
// Google keeps the full values.
func TestGoogleAdsSnapshotConfig_RedactsTracking(t *testing.T) {
	for _, tc := range []struct{ name, tpl, wantTpl string }{
		{"redirect", "https://t.example.com/click/s3cr3t?token=s3cr3t&u={lpurl}", "https://t.example.com"},
		{"lpurl", "{lpurl}?token=s3cr3t", "{lpurl}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := googleAdsConfig{
				TrackingURLTemplate: tc.tpl,
				FinalURLSuffix:      "ref=s3cr3t&src=x",
				URLCustomParameters: []googleAdsCustomParameterConfig{{Key: "tok", Value: "s3cr3t"}},
			}
			snap := googleAdsSnapshotConfig(cfg)
			if snap.TrackingURLTemplate != tc.wantTpl {
				t.Errorf("template = %q, want %q", snap.TrackingURLTemplate, tc.wantTpl)
			}
			if snap.FinalURLSuffix != "[redacted: 2 parameter(s)]" {
				t.Errorf("suffix = %q, want the parameter count alone", snap.FinalURLSuffix)
			}
			if len(snap.URLCustomParameters) != 1 || snap.URLCustomParameters[0] != (googleAdsCustomParameterConfig{Key: "tok"}) {
				t.Errorf("custom parameters = %+v, want the key alone", snap.URLCustomParameters)
			}
			if cfg.TrackingURLTemplate != tc.tpl || cfg.FinalURLSuffix != "ref=s3cr3t&src=x" || cfg.URLCustomParameters[0].Value != "s3cr3t" {
				t.Errorf("the outbound config was changed: %+v", cfg)
			}
		})
	}
}

// A suffix key is unchecked caller text too, so the snapshot keeps neither keys nor values, only
// how many parameters the suffix holds.
func TestSnapshotFinalURLSuffix(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"empty", "", ""},
		{"one", "ref=lfx", "[redacted: 1 parameter(s)]"},
		{"secret in key", "https://x.example.com/reset/s3cr3t=1&src=x", "[redacted: 2 parameter(s)]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := snapshotFinalURLSuffix(tc.in)
			if got != tc.want {
				t.Errorf("snapshotFinalURLSuffix(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if strings.Contains(got, "s3cr3t") || strings.Contains(got, "ref") {
				t.Errorf("snapshot %q keeps caller text", got)
			}
		})
	}
}

// G34 beside G16: one create carrying both a total budget and tracking sends both, the total on
// the budget and the tracking on the campaign.
func TestGoogleAds_TrackingWithTotalBudget(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsTrackingEnabled, "true")
	setGateEnv(t, constants.EnvGoogleAdsTotalBudgetEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	cfg := `{"googleAdsConfig":{"budget":500,"lifetimeBudget":true,"startDate":"2027-01-01","endDate":"2027-01-31",` +
		`"trackingUrlTemplate":"{lpurl}?src={_src}","urlCustomParameters":[{"key":"src","value":"kubecon"}]}}`
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if camp.BudgetType == nil || *camp.BudgetType != model.BudgetLifetime {
		t.Errorf("budget type = %v, want lifetime", camp.BudgetType)
	}
	if !strings.Contains(string(camp.Result), "500.00 total for the flight") {
		t.Errorf("result = %s, want the total budget step", camp.Result)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	want := `"trackingUrlTemplate":"{lpurl}?src={_src}"`
	if len(cap.campaigns) != 1 || !strings.Contains(string(cap.campaigns[0]), want) {
		t.Errorf("campaign creates = %s, want %s", cap.campaigns, want)
	}
}
