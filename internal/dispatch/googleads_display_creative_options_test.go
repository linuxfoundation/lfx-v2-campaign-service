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

// C13 (#1096) through Dispatch and PreflightCreate: the Display creative's videos, colours,
// flexibility and format are refused before the budget while
// GOOGLE_ADS_DISPLAY_CREATIVE_OPTIONS_ENABLED is not exactly "true".

const displayOptionsConfig = `{"googleAdsConfig":{"budget":50,"channel":"display",` +
	`"displayCreative":{"formatSetting":"NATIVE"}}}`

func TestGoogleAds_DisplayCreativeOptionsGate(t *testing.T) {
	for _, tc := range []struct{ name, env, cfg, fields string }{
		{"unset", unsetEnv, displayOptionsConfig, "displayCreative"},
		{"empty", "", `{"googleAdsConfig":{"budget":50,"channel":"display","displayCreative":{"youtubeVideoIds":["dQw4w9WgXcQ"]}}}`, "displayCreative"},
		{"wrong case", "TRUE", `{"googleAdsConfig":{"budget":50,"channel":"display","displayCreative":{"mainColor":"#000000","accentColor":"#ffffff"}}}`, "displayCreative"},
		{"explicit flexible true", "false", `{"googleAdsConfig":{"budget":50,"channel":"display","displayCreative":{"allowFlexibleColor":true}}}`, "displayCreative"},
		{"display ad group entry", "false",
			`{"googleAdsConfig":{"budget":50,"channel":"display","displayAdGroups":[{"name":"a"},{"name":"b","creative":{"accentColor":"#ffffff"}}]}}`,
			"displayAdGroups entry 2 creative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsDisplayCreativeOptionsEnabled, tc.env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(tc.cfg))
			if err == nil || !strings.Contains(err.Error(), "("+tc.fields+") are disabled on this deployment") ||
				!strings.Contains(err.Error(), constants.EnvGoogleAdsDisplayCreativeOptionsEnabled) {
				t.Fatalf("err = %v, want the C13 gate naming %s", err, tc.fields)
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

			perr := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, json.RawMessage(tc.cfg))
			if !errors.Is(perr, domain.ErrCreateConfigInvalid) || !strings.Contains(perr.Error(), "("+tc.fields+") are disabled") {
				t.Errorf("PreflightCreate = %v, want the synchronous C13 refusal", perr)
			}
		})
	}
}

// A case-variant duplicate whose later null would hide an earlier value from a raw read is still
// an option: Dispatch's decode keeps the earlier value, so the preflight refuses it with the flag
// off, at both creative levels.
func TestGoogleAds_DisplayCreativeOptionsDuplicateKeyIsPreflighted(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsDisplayCreativeOptionsEnabled, unsetEnv)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{})
	for _, cfg := range []string{
		`{"googleAdsConfig":{"budget":50,"channel":"display","displayCreative":{"FormatSetting":"NATIVE","formatSetting":null}}}`,
		`{"googleAdsConfig":{"budget":50,"channel":"display","displayAdGroups":[{"name":"a","creative":{"MainColor":"#003366","mainColor":null}}]}}`,
	} {
		err := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, json.RawMessage(cfg))
		if err == nil || !strings.Contains(err.Error(), constants.EnvGoogleAdsDisplayCreativeOptionsEnabled) {
			t.Errorf("PreflightCreate(%s) = %v, want the gate's refusal", cfg, err)
		}
	}
}

// With no option set, the gate is silent whatever the flag says.
func TestGoogleAds_DisplayCreativeOptionsAbsentPassThePreflight(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsDisplayCreativeOptionsEnabled, unsetEnv)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{})
	for _, cfg := range []string{
		`{"googleAdsConfig":{"budget":50,"channel":"display","displayCreative":{"businessName":"LF"}}}`,
		`{"googleAdsConfig":{"budget":50,"channel":"display","displayCreative":{"youtubeVideoIds":[],"mainColor":"","allowFlexibleColor":null}}}`,
		// Spaced empties decode as unset in Dispatch, so the preflight must read them so too.
		`{"googleAdsConfig":{"budget":50,"channel":"display","displayCreative":{"youtubeVideoIds":[ ],"formatSetting":null},` +
			`"displayAdGroups":[{"name":"a","creative":{"youtubeVideoIds":[` + "\n" + `]}}]}}`,
	} {
		if err := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, json.RawMessage(cfg)); !errors.Is(err, domain.ErrPreflightNotApplicable) {
			t.Errorf("PreflightCreate(%s) = %v, want ErrPreflightNotApplicable", cfg, err)
		}
	}
}

// The mapping carries every option to the client input, on the campaign creative and a group's.
func TestGoogleAds_DisplayCreativeOptionsMapping(t *testing.T) {
	var cfg googleAdsConfig
	raw := `{"displayCreative":{"youtubeVideoIds":["dQw4w9WgXcQ"],"mainColor":"#003366","accentColor":"#ffcc00",` +
		`"allowFlexibleColor":false,"formatSetting":"NON_NATIVE"}}`
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	got := googleAdsDisplayCreative(cfg.DisplayCreative)
	if len(got.YouTubeVideoIDs) != 1 || got.MainColor != "#003366" || got.AccentColor != "#ffcc00" ||
		got.AllowFlexibleColor == nil || *got.AllowFlexibleColor || got.FormatSetting != "NON_NATIVE" {
		t.Errorf("mapped = %+v", got)
	}
	if set := googleAdsDisplayCreativeOptionsSet(cfg); len(set) != 1 || set[0] != "displayCreative" {
		t.Errorf("options set = %v", set)
	}
}
