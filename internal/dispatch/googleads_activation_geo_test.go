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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
)

// #812: a Display or Demand Gen campaign with no location targeting spends wherever the ad
// account allows once enabled. ACTIVATE is refused when the row shows that, and allowed when
// the row cannot say (written before geo was recorded).

const geoGateServingResult = `{"adGroupId":"333","adId":"777"}`

// TestGoogleAdsGeoActivationGate_DecisionTable is the whole gate as one decision table: every
// combination of what the snapshot records, the row's age, the Result's positive-only record
// and its location criteria, with the answer and the 409 it gives. Read across a row:
//
//	snapshot  | absent, undecodable, no key, non-array (all "unrecorded"), null, [], blank,
//	          | exclusion-only, a non-array proximityTargets, positive, proximity-only
//	age       | old (before googleAdsGeoRecordedSince, or undated) / new
//	positive  | Result.positiveGeoCriterionIds: nil / [] (exclusions only, or no geo asked) /
//	          | non-empty
//	criteria  | Result.geoCriterionIds (campaign or ad group): none / some
//
// The positive record is checked first and decides alone; an unrecorded snapshot then defers
// to age and the criteria; a recorded one to what it asked for and the criteria.
func TestGoogleAdsGeoActivationGate_DecisionTable(t *testing.T) {
	const (
		pass       = ""
		none       = "no location or proximity targeting"
		notCreated = "no record of it being created"
		unverified = "no longer records its location targets"
	)
	snapshots := map[string]string{
		"absent":         "",
		"undecodable":    `[1]`,
		"no key":         `{"note":"x"}`,
		"non-array":      `{"geoTargets":"US"}`,
		"null":           `{"geoTargets":null,"proximityTargets":null}`,
		"empty":          `{"geoTargets":[]}`,
		"blank":          `{"geoTargets":[" "]}`,
		"exclusion-only": `{"geoTargets":[],"excludedGeoTargets":["CN"]}`,
		"positive":       `{"geoTargets":["US"]}`,
		"proximity-only": `{"geoTargets":null,"proximityTargets":[{"latitude":1,"longitude":2,"radius":5,"radiusUnit":"MILES"}]}`,
		"bad proximity":  `{"geoTargets":[],"proximityTargets":"x"}`,
	}
	unrecorded := []string{"absent", "undecodable", "no key", "non-array"}
	noneAsked := []string{"null", "empty", "blank", "exclusion-only", "bad proximity"}
	asked := []string{"positive", "proximity-only"}

	results := map[string]string{
		"positive [9], criteria":          `{"adGroupId":"333","adId":"777","geoCriterionIds":["9","10"],"positiveGeoCriterionIds":["9"]}`,
		"positive [], criteria":           `{"adGroupId":"333","adId":"777","geoCriterionIds":["10"],"positiveGeoCriterionIds":[]}`,
		"positive [], no criteria":        `{"adGroupId":"333","adId":"777","positiveGeoCriterionIds":[]}`,
		"positive nil, campaign criteria": `{"adGroupId":"333","adId":"777","geoCriterionIds":["9"]}`,
		"positive nil, ad-group criteria": `{"adGroups":[{"id":"333","adIds":["777"],"geoCriterionIds":["9"]}]}`,
		"positive nil, no criteria":       geoGateServingResult,
		"no result":                       "",
	}
	old := googleAdsGeoRecordedSince.Add(-24 * time.Hour)
	newer := googleAdsGeoRecordedSince.Add(24 * time.Hour)

	type row struct {
		snapshot string
		created  time.Time
		result   string
		want     string
	}
	var rows []row
	add := func(snaps []string, created time.Time, result, want string) {
		for _, sn := range snaps {
			rows = append(rows, row{sn, created, result, want})
		}
	}
	all := append(append(append([]string{}, unrecorded...), noneAsked...), asked...)
	for _, age := range []time.Time{{}, old, newer} {
		// 1. The positive-only record decides alone, whatever the snapshot or age says.
		add(all, age, "positive [9], criteria", pass)
		add(all, age, "positive [], criteria", none)
		add(all, age, "positive [], no criteria", none)
	}
	// 2. Unrecorded snapshot: an old or undated row passes; a newer one fails closed whatever
	// criteria it recorded, since they mix exclusions in (r3-f1).
	for _, age := range []time.Time{{}, old} {
		for _, res := range []string{"positive nil, campaign criteria", "positive nil, ad-group criteria", "positive nil, no criteria", "no result"} {
			add(unrecorded, age, res, pass)
		}
	}
	for _, res := range []string{"positive nil, campaign criteria", "positive nil, ad-group criteria", "positive nil, no criteria", "no result"} {
		add(unrecorded, newer, res, unverified)
	}
	// 3. Recorded snapshot, row without the positive record: age does not matter.
	for _, age := range []time.Time{{}, old, newer} {
		for _, res := range []string{"positive nil, campaign criteria", "positive nil, ad-group criteria", "positive nil, no criteria", "no result"} {
			add(noneAsked, age, res, none)
		}
		add(asked, age, "positive nil, campaign criteria", pass)
		add(asked, age, "positive nil, ad-group criteria", pass)
		add(asked, age, "positive nil, no criteria", notCreated)
		add(asked, age, "no result", notCreated)
	}

	seen := map[row]bool{}
	for _, r := range rows {
		if seen[r] {
			t.Fatalf("combination %+v is listed twice", r)
		}
		seen[r] = true
	}
	if want := len(all) * 3 * len(results); len(rows) != want {
		t.Fatalf("the table has %d rows, want every combination (%d)", len(rows), want)
	}
	for _, variant := range []string{googleAdsChannelDisplay, googleAdsChannelDemandGen} {
		for _, r := range rows {
			age := "undated"
			if r.created.Equal(old) {
				age = "old"
			} else if r.created.Equal(newer) {
				age = "new"
			}
			t.Run(variant+"/"+r.snapshot+"/"+age+"/"+r.result, func(t *testing.T) {
				snap, okS := snapshots[r.snapshot]
				res, okR := results[r.result]
				if !okS || !okR {
					t.Fatalf("row names an unknown snapshot %q or result %q", r.snapshot, r.result)
				}
				c := geoGateCampaign(variant, snap, res)
				c.CreatedAt = r.created
				err := googleAdsGeoActivationGate(c)
				if r.want == pass {
					if err != nil {
						t.Fatalf("want activate, got %v", err)
					}
					return
				}
				if !errors.Is(err, domain.ErrCampaignNotProvisioned) || !errors.Is(err, domain.ErrCampaignNoLocationTargeting) {
					t.Fatalf("want a refusal carrying both sentinels, got %v", err)
				}
				if !strings.Contains(err.Error(), r.want) {
					t.Errorf("refusal %q, want the %q message", err, r.want)
				}
			})
		}
	}
	// Channels other than Display and Demand Gen are never gated.
	c := geoGateCampaign(googleAdsChannelSearch, snapshots["null"], results["positive [], criteria"])
	c.CreatedAt = newer
	if err := googleAdsGeoActivationGate(c); err != nil {
		t.Errorf("Search must not be geo-gated: %v", err)
	}
}

// r3-f1: an exclusion-only row from before the positive record (geoCriterionIds holds only the
// exclusion, no positiveGeoCriterionIds) is refused while its config records geo, and must stay
// refused once the config is rewritten without geoTargets: the excluded criterion must not
// read as targeting. Re-saving the locations hands the decision back to the config.
func TestToggleStatus_RewrittenPrePositiveRecordExclusionRowStaysRefused(t *testing.T) {
	d, rec := toggleDispatcher(t)
	row := geoGateCampaign(googleAdsChannelDemandGen,
		`{"geoTargets":[],"excludedGeoTargets":["CN"]}`,
		`{"adGroupId":"333","adId":"777","geoCriterionIds":["10"]}`)
	row.CreatedAt = googleAdsGeoRecordedSince.Add(30 * 24 * time.Hour)
	if err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, row, model.CampaignRunActive); !errors.Is(err, domain.ErrCampaignNoLocationTargeting) {
		t.Fatalf("the exclusion-only row must be refused first, got %v", err)
	}
	row.ConfigSnapshot = []byte(`{"note":"x"}`)
	err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, row, model.CampaignRunActive)
	if !errors.Is(err, domain.ErrCampaignNoLocationTargeting) {
		t.Fatalf("rewriting the config must not let the excluded criterion clear the geo gate, got %v", err)
	}
	if !errors.Is(err, domain.ErrCampaignLocationTargetingUnconfirmed) {
		t.Errorf("the refusal must say the targeting is unconfirmed, not absent, got %v", err)
	}
	if !strings.Contains(err.Error(), "save them (geoTargets) again from LFX") {
		t.Errorf("the refusal must name the remedy, got %q", err)
	}
	if paths, _ := rec.seen(); len(paths) != 0 {
		t.Errorf("a refused activate must not reach Google, got %v", paths)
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
			// Job polling reads the Result's "warnings" key, not its steps.
			var res googleads.CampaignResult
			if err := json.Unmarshal(camp.Result, &res); err != nil {
				t.Fatalf("decode result: %v", err)
			}
			if got := strings.Contains(strings.Join(res.Warnings, "\n"), "no location or proximity targeting"); got != tc.want {
				t.Errorf("warning in Result.warnings = %v, want %v; warnings %v", got, tc.want, res.Warnings)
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
