// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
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
