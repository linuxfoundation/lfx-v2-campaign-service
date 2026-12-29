// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// TestMeta_PreflightCreate_LocationOptionsFlag: postal codes and excluded places need their own
// flag; on, a block that sets only them needs no audience flag, and a bad key is a 400.
func TestMeta_PreflightCreate_LocationOptionsFlag(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		t.Setenv(constants.EnvMetaLocationOptionsEnabled, "on")
		t.Setenv(constants.EnvMetaRegionTargetingEnabled, "true")
		t.Setenv(constants.EnvMetaAudienceTargetingEnabled, "true")
		const disabled = " is disabled on this deployment (META_LOCATION_OPTIONS_ENABLED is not \"true\")"
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "zips", config: `{"metaConfig":{"targeting":{"zips":["US:94304"]}}}`, want: "metaConfig.targeting.zips" + disabled},
			{name: "excluded regions", config: `{"metaConfig":{"targeting":{"excludedRegions":["3847"]}}}`, want: "metaConfig.targeting.excludedRegions" + disabled},
			{name: "excluded cities", config: `{"metaConfig":{"targeting":{"excludedCities":["2420605"]}}}`, want: "metaConfig.targeting.excludedCities" + disabled},
			{name: "city radius", config: `{"metaConfig":{"targeting":{"cities":["2420605"],"cityRadius":{"distance":25,"unit":"mile"}}}}`, want: "metaConfig.targeting.cityRadius" + disabled},
		})
	})
	t.Run("on, audience flag off", func(t *testing.T) {
		t.Setenv(constants.EnvMetaLocationOptionsEnabled, "true")
		t.Setenv(constants.EnvMetaRegionTargetingEnabled, "true")
		t.Setenv(constants.EnvMetaAudienceTargetingEnabled, "false")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "all three", config: `{"metaConfig":{"targeting":{"zips":["US:94304"],"excludedRegions":["3847"],"excludedCities":["2420605"]}}}`},
			{name: "a bare postal code", config: `{"metaConfig":{"targeting":{"zips":["94304"]}}}`,
				want: `invalid campaign config: metaConfig.targeting: zips entry "94304" is not a Meta postal code key`},
			{name: "city radius", config: `{"metaConfig":{"targeting":{"cities":["2420605"],"cityRadius":{"distance":25,"unit":"mile"}}}}`},
			{name: "a radius with no city", config: `{"metaConfig":{"targeting":{"cityRadius":{"distance":25,"unit":"mile"}}}}`, want: "cityRadius needs at least one entry in cities"},
			{name: "a fractional radius", config: `{"metaConfig":{"targeting":{"cities":["2420605"],"cityRadius":{"distance":12.5,"unit":"mile"}}}}`, want: "cityRadius (an object of distance, an integer, and unit, a string)"},
			{name: "a region name", config: `{"metaConfig":{"targeting":{"excludedRegions":["California"]}}}`,
				want: `excludedRegions entry "California" is not a Meta region key`},
		})
	})
}

// TestMeta_PreflightCreate_GeoMarketsFlag: metro areas need their own flag, and on, no other (#1181).
func TestMeta_PreflightCreate_GeoMarketsFlag(t *testing.T) {
	const config = `{"metaConfig":{"targeting":{"geoMarkets":["COMSCORE_MARKET:2001"]}}}`
	t.Setenv(constants.EnvMetaLocationOptionsEnabled, "true")
	t.Setenv(constants.EnvMetaGeoMarketTargetingEnabled, "TRUE")
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{{name: "off", config: config,
		want: "metaConfig.targeting.geoMarkets is disabled on this deployment (META_GEO_MARKET_TARGETING_ENABLED is not \"true\")"}})
	t.Setenv(constants.EnvMetaGeoMarketTargetingEnabled, "true")
	t.Setenv(constants.EnvMetaAudienceTargetingEnabled, "false")
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{{name: "on", config: config},
		{name: "an old key", config: `{"metaConfig":{"targeting":{"geoMarkets":["DMA:501"]}}}`, want: `geoMarkets entry "DMA:501" is not a Meta metro area key`}})
}

// TestMeta_PreflightCreate_PointRadiusFlag: points need their own flag, and on, no other (#1229).
func TestMeta_PreflightCreate_PointRadiusFlag(t *testing.T) {
	const config = `{"metaConfig":{"targeting":{"customLocations":[{"latitude":40.7672,"longitude":-111.895,"distance":5,"unit":"mile"}]}}}`
	t.Setenv(constants.EnvMetaLocationOptionsEnabled, "true")
	t.Setenv(constants.EnvMetaPointRadiusEnabled, "1")
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{{name: "off", config: config,
		want: "metaConfig.targeting.customLocations is disabled on this deployment (META_POINT_RADIUS_ENABLED is not \"true\")"}})
	t.Setenv(constants.EnvMetaPointRadiusEnabled, "true")
	t.Setenv(constants.EnvMetaAudienceTargetingEnabled, "false")
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{{name: "on", config: config},
		{name: "a text latitude", config: strings.Replace(config, "40.7672", `"40.7672"`, 1), want: "customLocations (a list of objects of latitude and longitude, numbers"},
		{name: "a sanctioned country", config: strings.NewReplacer("40.7672", "35.6892", "-111.895", "51.389").Replace(config), want: "customLocations[0] reaches IR"}})
}

// TestRecordMetaTargeting_CityRadius: the recorded radius stands for every recorded city, so it goes
// when an update adds a city (sent without one) or leaves none, and stays otherwise (#1048).
func TestRecordMetaTargeting_CityRadius(t *testing.T) {
	for _, tc := range []struct {
		name string
		u    meta.TargetingUpdate
		keep bool
	}{
		{"a city removed", meta.TargetingUpdate{Cities: []string{"2"}}, true},
		{"a city recorded with spaces", meta.TargetingUpdate{Cities: []string{"1"}}, true},
		{"cities not named", meta.TargetingUpdate{Locales: []int{6}}, true},
		{"a city added", meta.TargetingUpdate{Cities: []string{"1", "2", "3"}}, false},
		{"cities cleared", meta.TargetingUpdate{Cities: []string{}, Countries: []string{"US"}}, false},
	} {
		c := &model.Campaign{ConfigSnapshot: json.RawMessage(`{"targeting":{"cities":[" 1 ","2"],"cityRadius":{"distance":25,"unit":"mile"}}}`)}
		recordMetaTargeting(c, "", tc.u)
		if got := strings.Contains(string(c.ConfigSnapshot), "cityRadius"); got != tc.keep {
			t.Errorf("%s: snapshot = %s, want cityRadius kept: %v", tc.name, c.ConfigSnapshot, tc.keep)
		}
	}
}
