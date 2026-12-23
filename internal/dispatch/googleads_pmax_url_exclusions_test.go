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

// C11 part 1 (#1085): Performance Max URL exclusions behind GOOGLE_ADS_PMAX_URL_EXCLUSIONS_ENABLED.

func pmaxURLExclusionsExtra() map[string]any {
	return map[string]any{
		"performanceMaxFinalUrlExpansion": true,
		"performanceMaxUrlExclusions": []map[string]string{
			{"url": "/careers"},
			{"url": "https://events.example.org/about/", "match": "equals"},
		},
	}
}

// Anything but exactly "true" refuses the list before any request, the budget included.
func TestGoogleAds_PMaxURLExclusionsGate(t *testing.T) {
	for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
		t.Run("env="+env, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsPMaxURLExclusionsEnabled, env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds,
				pmaxSignalsConfig(t, "performance-max", pmaxURLExclusionsExtra()))
			if err == nil || !strings.Contains(err.Error(), "performanceMaxUrlExclusions is disabled") ||
				!strings.Contains(err.Error(), constants.EnvGoogleAdsPMaxURLExclusionsEnabled) {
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

			// The synchronous gate answers the same, as a 400 before any job.
			cfg := pmaxSignalsConfig(t, "performance-max", pmaxURLExclusionsExtra())
			if err := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, cfg); !errors.Is(err, domain.ErrCreateConfigInvalid) ||
				!strings.Contains(err.Error(), "performanceMaxUrlExclusions is disabled") {
				t.Errorf("PreflightCreate = %v, want the gate refusal", err)
			}
		})
	}
}

// With the flag on the entries reach the PMax campaign as negative webpage criteria, and
// PreflightCreate no longer applies.
func TestGoogleAds_PMaxURLExclusionsReachTheAPI(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsPMaxURLExclusionsEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	cfg := pmaxSignalsConfig(t, "performance-max", pmaxURLExclusionsExtra())
	if err := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, cfg); !errors.Is(err, domain.ErrPreflightNotApplicable) {
		t.Fatalf("PreflightCreate = %v, want ErrPreflightNotApplicable", err)
	}
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	body := string(cap.campaignCriteriaWith("webpage"))
	for _, want := range []string{`"operator":"CONTAINS","argument":"/careers"`,
		`"operator":"EQUALS","argument":"https://events.example.org/about/"`,
		`"negative":true`, `"campaign":"customers/1234567890/campaigns/222"`} {
		if !strings.Contains(body, want) {
			t.Errorf("campaignCriteria = %q, want it to contain %s", body, want)
		}
	}
}

// An empty list is absent: no gate, nothing new sent.
func TestGoogleAds_PMaxURLExclusionsEmptyListIsAbsent(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsPMaxURLExclusionsEnabled, unsetEnv)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{})
	cfg := json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"performance-max","performanceMaxUrlExclusions":[]}}`)
	if err := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, cfg); !errors.Is(err, domain.ErrPreflightNotApplicable) {
		t.Fatalf("PreflightCreate = %v, want ErrPreflightNotApplicable", err)
	}
}

// The snapshot keeps no query or path of an exclusion URL, and the config sent to Google keeps
// the full value; a value that is not a list is refused for its shape before any job.
func TestGoogleAds_PMaxURLExclusionsSnapshotAndShape(t *testing.T) {
	cfg := googleAdsConfig{PerformanceMaxURLExclusions: []googleAdsURLExclusionConfig{
		{URL: "https://events.example.org/private?token=s3cret", Match: "equals"},
		{URL: "/careers?token=s3cret"},
		{URL: "//events.example.org/s3cret/page"},
		{URL: "/reset/s3cret"},
	}}
	snap := googleAdsSnapshotConfig(cfg)
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	if strings.Contains(string(raw), "s3cret") || strings.Contains(string(raw), "example.org") {
		t.Errorf("snapshot = %s, want no exclusion url kept", raw)
	}
	if got := len(snap.PerformanceMaxURLExclusions); got != 4 || snap.PerformanceMaxURLExclusions[0].Match != "equals" {
		t.Errorf("snapshot exclusions = %+v, want all four entries with their match", snap.PerformanceMaxURLExclusions)
	}
	if cfg.PerformanceMaxURLExclusions[0].URL != "https://events.example.org/private?token=s3cret" {
		t.Errorf("the config sent to Google was changed: %q", cfg.PerformanceMaxURLExclusions[0].URL)
	}

	setGateEnv(t, constants.EnvGoogleAdsPMaxURLExclusionsEnabled, "true")
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{})
	bad := json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"performance-max","performanceMaxUrlExclusions":"/careers"}}`)
	if err := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, bad); !errors.Is(err, domain.ErrCreateConfigInvalid) ||
		!strings.Contains(err.Error(), "performanceMaxUrlExclusions must be a list") {
		t.Errorf("PreflightCreate = %v, want the shape refusal", err)
	}
	// A list of strings is refused too, naming what an entry is, before any job exists.
	strs := json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"performance-max","performanceMaxUrlExclusions":["/careers"]}}`)
	if err := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, strs); !errors.Is(err, domain.ErrCreateConfigInvalid) ||
		!strings.Contains(err.Error(), "must be a list of objects with a url and an optional match") {
		t.Errorf("PreflightCreate = %v, want the entry shape refusal", err)
	}
}
