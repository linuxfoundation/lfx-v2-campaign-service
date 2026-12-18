// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const (
	subExclExtra   = `,"geoTargets":["US"],"excludedSubCountryGeoTargets":["us-ny","662"]`
	subExclConfirm = `{"data":[{"geolocation":{"id":"US-NY","country":"US"}},{"geolocation":{"id":"662","country":"US"}}]}`
)

// Off (unset, or anything but the exact "true"): the field is a synchronous 400 naming the flag,
// refused again at dispatch, with no Reddit call of any kind.
func TestReddit_SubCountryExclusions_GateOff(t *testing.T) {
	for _, flag := range []string{"", "false", "TRUE", "1", " true"} {
		t.Setenv(constants.EnvRedditSubCountryExclusionsEnabled, flag)
		f := &geoValidatingRedditAPI{validationBody: subExclConfirm}
		d := f.start(t)
		err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, redditAudienceCfg(subExclExtra))
		if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), `invalid campaign config: redditConfig.excludedSubCountryGeoTargets: disabled on this deployment (REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED is not "true")`) {
			t.Fatalf("flag %q: PreflightCreate = %v", flag, err)
		}
		_, derr := d.Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, redditAudienceCfg(subExclExtra))
		requirePreCreate(t, derr)
		if !errors.Is(derr, domain.ErrCreateConfigInvalid) {
			t.Fatalf("flag %q: Dispatch = %v", flag, derr)
		}
		if p := f.seen(); len(p) != 0 {
			t.Fatalf("flag %q: Reddit was called: %v", flag, p)
		}
	}
}

// Whatever the flag, an absent field is no change, and null, [], a non-array, a non-string entry or
// a case variant of the key is a synchronous 400, refused again at dispatch.
func TestReddit_SubCountryExclusions_RawKey(t *testing.T) {
	for _, flag := range []string{"", "true"} {
		t.Setenv(constants.EnvRedditSubCountryExclusionsEnabled, flag)
		d := NewRedditDispatcher(fakeConnReader{conn: activeRedditConn(goodRedditCreds)}, identityEncryptor{})
		if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, redditAudienceCfg(``)); !errors.Is(err, domain.ErrPreflightNotApplicable) {
			t.Fatalf("flag %q, absent: PreflightCreate = %v, want not applicable", flag, err)
		}
		for extra, want := range map[string]string{
			`,"excludedSubCountryGeoTargets":null`:      "redditConfig.excludedSubCountryGeoTargets: must be an array of strings",
			`,"excludedSubCountryGeoTargets":"US-CA"`:   "redditConfig.excludedSubCountryGeoTargets: must be an array of strings",
			`,"excludedSubCountryGeoTargets":[662]`:     "redditConfig.excludedSubCountryGeoTargets: must be an array of strings",
			`,"excludedSubCountryGeoTargets":[]`:        "redditConfig.excludedSubCountryGeoTargets: an empty list is refused",
			`,"ExcludedSubCountryGeoTargets":["US-CA"]`: `"ExcludedSubCountryGeoTargets" is not a config field; use "excludedSubCountryGeoTargets"`,
		} {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, redditAudienceCfg(extra))
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), want) {
				t.Fatalf("flag %q, %s: PreflightCreate = %v, want %q", flag, extra, err, want)
			}
			_, derr := d.Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, redditAudienceCfg(extra))
			requirePreCreate(t, derr)
			if !strings.Contains(derr.Error(), want) {
				t.Fatalf("flag %q, %s: Dispatch = %v", flag, extra, derr)
			}
		}
	}
}

// On, a rule breach is a config-only 400: no credential lookup, no Reddit call, not marked as
// upstream-consulted.
func TestReddit_SubCountryExclusions_RuleBreachRefusedBeforeAnyCall(t *testing.T) {
	t.Setenv(constants.EnvRedditSubCountryExclusionsEnabled, "true")
	t.Setenv(constants.EnvRedditSubCountryGeoEnabled, "true")
	t.Setenv(constants.EnvRedditTargetingExclusionsEnabled, "true")
	for extra, want := range map[string]string{
		`,"excludedSubCountryGeoTargets":["US"]`:                                                   "redditConfig.excludedSubCountryGeoTargets: entry 1 (\"US\") is a whole country; put it in excludedGeoTargets",
		`,"geoTargets":["CA"],"excludedSubCountryGeoTargets":["US-CA"]`:                            "which this create does not target",
		`,"subCountryGeoTargets":["US-CA"],"excludedSubCountryGeoTargets":["662"]`:                 "which this create targets only through subCountryGeoTargets",
		`,"geoTargets":["US"],"excludedGeoTargets":["GB"],"excludedSubCountryGeoTargets":["GB:1"]`: "is inside GB, which excludedGeoTargets already excludes",
	} {
		f := &geoValidatingRedditAPI{validationBody: subExclConfirm}
		d := f.start(t)
		err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, redditAudienceCfg(extra))
		if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: PreflightCreate = %v, want a 400 containing %q", extra, err, want)
		}
		var consulted interface{ UpstreamConsulted() bool }
		if errors.As(err, &consulted) {
			t.Errorf("%s: a rule breach is decided on the config alone", extra)
		}
		_, derr := d.Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, redditAudienceCfg(extra))
		requirePreCreate(t, derr)
		if p := f.seen(); len(p) != 0 {
			t.Fatalf("%s: Reddit was called: %v", extra, p)
		}
	}
}

// On: the pre-check confirms the ids, Dispatch confirms them again before the campaign is created,
// and they follow the country exclusions in excluded_geolocations. With sub-country targets too,
// both lists share one validations read in each phase.
func TestReddit_SubCountryExclusions_ConfirmedAndSent(t *testing.T) {
	t.Setenv(constants.EnvRedditSubCountryExclusionsEnabled, "true")
	t.Setenv(constants.EnvRedditSubCountryGeoEnabled, "true")
	t.Setenv(constants.EnvRedditTargetingExclusionsEnabled, "true")
	f := &geoValidatingRedditAPI{validationBody: `{"data":[{"geolocation":{"id":"CA:6167865","country":"CA"}},{"geolocation":{"id":"US-NY","country":"US"}},{"geolocation":{"id":"662","country":"US"}}]}`}
	d := f.start(t)
	cfg := redditAudienceCfg(subExclExtra + `,"subCountryGeoTargets":["CA:6167865"],"excludedGeoTargets":["RU"]`)
	if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, cfg); err != nil {
		t.Fatalf("PreflightCreate = %v, want nil (checked and accepted)", err)
	}
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	tg := targetingOf(t, f.adGroups()[0])
	if !reflect.DeepEqual(tg["excluded_geolocations"], []any{"RU", "US-NY", "662"}) {
		t.Errorf("excluded_geolocations = %v", tg["excluded_geolocations"])
	}
	if !reflect.DeepEqual(tg["geolocations"], []any{"US", "CA:6167865"}) {
		t.Errorf("geolocations = %v", tg["geolocations"])
	}
	paths := f.seen()
	validations, campaignAt := 0, -1
	for i, p := range paths {
		if strings.HasSuffix(p, "/targeting/geolocations_validations") {
			validations++
			if campaignAt >= 0 {
				t.Fatalf("validation after the campaign create: %v", paths)
			}
		}
		if strings.HasPrefix(p, "POST ") && strings.HasSuffix(p, "/campaigns") && campaignAt < 0 {
			campaignAt = i
		}
	}
	if validations != 2 || campaignAt < 0 {
		t.Fatalf("want one validation in each of PreflightCreate and Dispatch, then a create: %v", paths)
	}
}

// On: an id Reddit marks untargetable is a synchronous 400 marked as upstream-consulted, and
// Dispatch refuses it again with nothing created (no campaign POST).
func TestReddit_SubCountryExclusions_UntargetableIDRefusedBeforeCreate(t *testing.T) {
	t.Setenv(constants.EnvRedditSubCountryExclusionsEnabled, "true")
	f := &geoValidatingRedditAPI{validationBody: `{"data":[{"geolocation":{"id":"US-NY","country":"US"}},{"geolocation":{"id":"662"},"error_message":"not targetable"}]}`}
	d := f.start(t)
	err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, redditAudienceCfg(subExclExtra))
	if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), `invalid campaign config: redditConfig.excludedSubCountryGeoTargets: entry 2 ("662") is not a targetable Reddit geolocation`) {
		t.Fatalf("PreflightCreate = %v", err)
	}
	var consulted interface{ UpstreamConsulted() bool }
	if !errors.As(err, &consulted) || !consulted.UpstreamConsulted() {
		t.Error("the refusal must say a platform read produced it")
	}
	_, derr := d.Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, redditAudienceCfg(subExclExtra))
	requirePreCreate(t, derr)
	if !strings.Contains(derr.Error(), "excludedSubCountryGeoTargets: entry 2") {
		t.Errorf("Dispatch = %v", derr)
	}
	requireNoRedditWrite(t, f.seen())
}

// The persisted snapshot keeps the list as normalized ids pass through (sanitized like
// subCountryGeoTargets) and leaves an omitted one absent, so a snapshot replays through the gate.
func TestReddit_SubCountryExclusions_Snapshot(t *testing.T) {
	raw, _ := json.Marshal(redditSnapshotConfig(redditConfig{GeoTargets: []string{"US"}}))
	if strings.Contains(string(raw), "excludedSubCountryGeoTargets") {
		t.Fatalf("an omitted list must stay absent: %s", raw)
	}
	snap := redditSnapshotConfig(redditConfig{ExcludedSubCountryGeoTargets: []string{"US-NY", "https://user:pw@evil.example/x"}})
	if snap.ExcludedSubCountryGeoTargets[0] != "US-NY" || strings.Contains(snap.ExcludedSubCountryGeoTargets[1], "pw") {
		t.Fatalf("snapshot = %v", snap.ExcludedSubCountryGeoTargets)
	}
}
