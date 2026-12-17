// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// #812: a Display or Demand Gen campaign with no location targeting spends wherever the ad
// account allows once enabled. ACTIVATE is refused when the row shows that, and allowed when
// the row cannot say (written before geo was recorded).

const geoGateServingResult = `{"adGroupId":"333","adId":"777"}`

func TestGoogleAdsRecordedGeo(t *testing.T) {
	cases := []struct {
		name   string
		config string
		result string
		want   googleAdsGeoRecord
	}{
		{"no snapshot", "", geoGateServingResult, googleAdsGeoNotRecorded},
		{"undecodable snapshot", `[1]`, geoGateServingResult, googleAdsGeoNotRecorded},
		{"snapshot before geoTargets existed", `{"channel":"demand-gen"}`, geoGateServingResult, googleAdsGeoNotRecorded},
		{"geoTargets of the wrong type", `{"geoTargets":"US"}`, geoGateServingResult, googleAdsGeoNotRecorded},
		{"null geoTargets", `{"geoTargets":null,"proximityTargets":null}`, geoGateServingResult, googleAdsGeoNone},
		{"blank geoTargets only", `{"geoTargets":[" "]}`, geoGateServingResult, googleAdsGeoNone},
		{"exclusions alone do not bound it", `{"geoTargets":[],"excludedGeoTargets":["CN"]}`, `{"adGroupId":"333","adId":"777","geoCriterionIds":["9"]}`, googleAdsGeoNone},
		{"asked, campaign-level criteria recorded", `{"geoTargets":["US"]}`, `{"adGroupId":"333","adId":"777","geoCriterionIds":["9"]}`, googleAdsGeoTargeted},
		{"asked, ad-group criteria recorded", `{"geoTargets":["US"]}`, `{"adGroups":[{"id":"333","adIds":["777"],"geoCriterionIds":["9"]}]}`, googleAdsGeoTargeted},
		{"proximity asked and recorded", `{"geoTargets":null,"proximityTargets":[{"latitude":1,"longitude":2,"radius":5,"radiusUnit":"MILES"}]}`, `{"geoCriterionIds":["9"]}`, googleAdsGeoTargeted},
		{"asked, nothing recorded", `{"geoTargets":["US"]}`, geoGateServingResult, googleAdsGeoNotCreated},
		{"asked, no result", `{"geoTargets":["US"]}`, "", googleAdsGeoNotCreated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &model.Campaign{ConfigSnapshot: []byte(tc.config), Result: []byte(tc.result)}
			if got := googleAdsRecordedGeo(c); got != tc.want {
				t.Errorf("googleAdsRecordedGeo = %d, want %d", got, tc.want)
			}
		})
	}
}

// A snapshot that does not record geo only passes on a row created before geo was recorded.
// On a newer row it means the caller rewrote the snapshot (UpdateCampaign), so the Result,
// which no caller writes, decides.
func TestGoogleAdsRecordedGeo_UnrecordedSnapshotOnANewerRowFallsBackToTheResult(t *testing.T) {
	newer := googleAdsGeoRecordedSince.Add(24 * time.Hour)
	older := googleAdsGeoRecordedSince.Add(-24 * time.Hour)
	cases := []struct {
		name    string
		created time.Time
		config  string
		result  string
		want    googleAdsGeoRecord
	}{
		{"older row, no key", older, `{"channel":"demand-gen"}`, geoGateServingResult, googleAdsGeoNotRecorded},
		{"newer row, rewritten without the key, no criteria", newer, `{"note":"x"}`, geoGateServingResult, googleAdsGeoNone},
		{"newer row, rewritten to a non-array", newer, `{"geoTargets":"US"}`, geoGateServingResult, googleAdsGeoNone},
		{"newer row, no snapshot, no criteria", newer, "", geoGateServingResult, googleAdsGeoNone},
		{"newer row from before the positive record, any criterion counts", newer, `{"note":"x"}`, `{"adGroupId":"333","adId":"777","geoCriterionIds":["9"]}`, googleAdsGeoTargeted},
		{"newer row, positive criterion recorded", newer, `{"note":"x"}`, `{"geoCriterionIds":["9","10"],"positiveGeoCriterionIds":["9"]}`, googleAdsGeoTargeted},
		{"newer row, exclusions alone recorded", newer, `{"note":"x"}`, `{"geoCriterionIds":["10"],"positiveGeoCriterionIds":[]}`, googleAdsGeoNone},
		{"asked, exclusions alone recorded", newer, `{"geoTargets":["US"]}`, `{"geoCriterionIds":["10"],"positiveGeoCriterionIds":[]}`, googleAdsGeoNotCreated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &model.Campaign{CreatedAt: tc.created, ConfigSnapshot: []byte(tc.config), Result: []byte(tc.result)}
			if got := googleAdsRecordedGeo(c); got != tc.want {
				t.Errorf("googleAdsRecordedGeo = %d, want %d", got, tc.want)
			}
		})
	}
}

// The bypass the review found: a refused campaign's config rewritten through UpdateCampaign
// (here, the row after that write) must still be refused.
func TestToggleStatus_RewrittenSnapshotDoesNotClearTheGeoGate(t *testing.T) {
	d, rec := toggleDispatcher(t)
	row := geoGateCampaign(googleAdsChannelDisplay, `{"geoTargets":null}`, geoGateServingResult)
	row.CreatedAt = googleAdsGeoRecordedSince.Add(30 * 24 * time.Hour)
	if err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, row, model.CampaignRunActive); !errors.Is(err, domain.ErrCampaignNoLocationTargeting) {
		t.Fatalf("the untargeted row must be refused first, got %v", err)
	}
	row.ConfigSnapshot = []byte(`{"note":"x"}`)
	if err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, row, model.CampaignRunActive); !errors.Is(err, domain.ErrCampaignNoLocationTargeting) {
		t.Fatalf("rewriting the config must not clear the geo gate, got %v", err)
	}
	if paths, _ := rec.seen(); len(paths) != 0 {
		t.Errorf("a refused activate must not reach Google, got %v", paths)
	}
}

func geoGateCampaign(variant, config, result string) *model.Campaign {
	return &model.Campaign{
		Platform:           model.ProviderGoogleAds,
		PlatformCampaignID: "777",
		Variant:            variant,
		ConfigSnapshot:     []byte(config),
		Result:             []byte(result),
	}
}

func TestToggleStatus_UntargetedDisplayAndDemandGenAreRefused(t *testing.T) {
	for _, variant := range []string{googleAdsChannelDisplay, googleAdsChannelDemandGen} {
		t.Run(variant, func(t *testing.T) {
			d, rec := toggleDispatcher(t)
			err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds,
				geoGateCampaign(variant, `{"geoTargets":null}`, geoGateServingResult), model.CampaignRunActive)
			if !errors.Is(err, domain.ErrCampaignNotProvisioned) || !errors.Is(err, domain.ErrCampaignNoLocationTargeting) {
				t.Fatalf("an untargeted %s campaign must be refused with both sentinels, got %v", variant, err)
			}
			if !strings.Contains(err.Error(), "no location or proximity targeting") {
				t.Errorf("the refusal must name the missing targeting, got %v", err)
			}
			if paths, _ := rec.seen(); len(paths) != 0 {
				t.Errorf("a refused activate must not reach Google, got %v", paths)
			}
		})
	}
}

func TestToggleStatus_DisplayWhoseGeoWasNeverCreatedIsRefused(t *testing.T) {
	d, _ := toggleDispatcher(t)
	err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds,
		geoGateCampaign(googleAdsChannelDisplay, `{"geoTargets":["US"]}`, geoGateServingResult), model.CampaignRunActive)
	if !errors.Is(err, domain.ErrCampaignNotProvisioned) || !strings.Contains(err.Error(), "no record of it being created") {
		t.Fatalf("geo asked for but never recorded must be refused, got %v", err)
	}
}

func TestToggleStatus_GeoGateLetsThroughWhatItShould(t *testing.T) {
	cases := []struct{ name, variant, config, result string }{
		{"targeted Display", googleAdsChannelDisplay, `{"geoTargets":["US"]}`, `{"adGroupId":"333","adId":"777","geoCriterionIds":["9"]}`},
		{"Demand Gen written before geo was recorded", googleAdsChannelDemandGen, `{"channel":"demand-gen"}`, geoGateServingResult},
		{"untargeted Search is not this gate's", googleAdsChannelSearch, `{"geoTargets":null}`, `{"adGroupId":"333","adId":"777","keywordCriteriaIds":["5"]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := toggleDispatcher(t)
			if err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds,
				geoGateCampaign(tc.variant, tc.config, tc.result), model.CampaignRunActive); err != nil {
				t.Fatalf("must activate: %v", err)
			}
		})
	}
}

func TestToggleStatus_UntargetedDisplayStillPauses(t *testing.T) {
	d, _ := toggleDispatcher(t)
	if err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds,
		geoGateCampaign(googleAdsChannelDisplay, `{"geoTargets":null}`, geoGateServingResult), model.CampaignRunPaused); err != nil {
		t.Fatalf("pausing an untargeted campaign must never be refused: %v", err)
	}
}

func TestGoogleAdsNoGeoStep(t *testing.T) {
	cases := []struct {
		name    string
		channel string
		cfg     googleAdsConfig
		want    bool
	}{
		{"untargeted Display", googleAdsChannelDisplay, googleAdsConfig{}, true},
		{"untargeted Demand Gen", googleAdsChannelDemandGen, googleAdsConfig{ExcludedGeoTargets: []string{"CN"}}, true},
		{"targeted Display", googleAdsChannelDisplay, googleAdsConfig{GeoTargets: []string{"US"}}, false},
		{"proximity Display", googleAdsChannelDisplay, googleAdsConfig{ProximityTargets: []googleAdsProximityConfig{{}}}, false},
		{"untargeted Search", googleAdsChannelSearch, googleAdsConfig{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := googleAdsNoGeoStep(tc.channel, tc.cfg) != ""; got != tc.want {
				t.Errorf("step present = %v, want %v", got, tc.want)
			}
		})
	}
}

// The create-time half of #812, through Dispatch: an untargeted Display create records the
// warning in the steps the operator reads; a targeted one does not.
func TestGoogleAds_UntargetedDisplayCreateWarnsInItsSteps(t *testing.T) {
	for _, tc := range []struct {
		name string
		geo  []string
		want bool
	}{{"untargeted", nil, true}, {"targeted", []string{"US"}, false}} {
		t.Run(tc.name, func(t *testing.T) {
			opts, _ := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			inner := map[string]any{"budget": 50, "channel": "display"}
			if tc.geo != nil {
				inner["geoTargets"] = tc.geo
			}
			raw, err := json.Marshal(map[string]any{"googleAdsConfig": inner})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, raw)
			if err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			if got := strings.Contains(string(camp.Result), "no location or proximity targeting"); got != tc.want {
				t.Errorf("warning step present = %v, want %v; result %s", got, tc.want, camp.Result)
			}
		})
	}
}

// Copilot's follow-up: an exclusion-only campaign, rewritten through UpdateCampaign, must not
// pass on the strength of its excluded locations.
func TestToggleStatus_RewrittenExclusionOnlyCampaignStaysRefused(t *testing.T) {
	d, _ := toggleDispatcher(t)
	row := geoGateCampaign(googleAdsChannelDisplay, `{"note":"x"}`,
		`{"adGroupId":"333","adId":"777","geoCriterionIds":["10"],"positiveGeoCriterionIds":[]}`)
	row.CreatedAt = googleAdsGeoRecordedSince.Add(30 * 24 * time.Hour)
	if err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, row, model.CampaignRunActive); !errors.Is(err, domain.ErrCampaignNoLocationTargeting) {
		t.Fatalf("an exclusion-only campaign must stay refused after a config rewrite, got %v", err)
	}
}
