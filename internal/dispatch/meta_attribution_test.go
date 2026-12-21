// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// TestMeta_PreflightCreate_AttributionSetting: off, the setting is a 400 naming
// META_ATTRIBUTION_SETTING_ENABLED; on, the conversions-only rule and the window combinations are
// 400s; a wrong-typed setting is refused on its type rather than read as absent.
func TestMeta_PreflightCreate_AttributionSetting(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		t.Setenv(constants.EnvMetaAttributionSettingEnabled, "TRUE")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "absent", config: `{"metaConfig":{"objective":"conversions","pixelId":"1234567890"}}`},
			{name: "null", config: `{"metaConfig":{"objective":"conversions","pixelId":"1234567890","attributionSetting":null}}`},
			{name: "setting", config: `{"metaConfig":{"objective":"conversions","pixelId":"1234567890","attributionSetting":{"clickThroughDays":7}}}`,
				want: "metaConfig.attributionSetting is disabled on this deployment (META_ATTRIBUTION_SETTING_ENABLED is not \"true\")"},
		})
	})
	t.Run("on", func(t *testing.T) {
		t.Setenv(constants.EnvMetaAttributionSettingEnabled, "true")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "conversions", config: `{"metaConfig":{"objective":"Conversions","pixelId":"1234567890","attributionSetting":{"clickThroughDays":7,"viewThroughDays":1,"engagedViewDays":1}}}`},
			{name: "traffic", config: `{"metaConfig":{"attributionSetting":{"clickThroughDays":7}}}`,
				want: `invalid campaign config: metaConfig.attributionSetting: applies only to the conversions objective`},
			{name: "engaged view without view", config: `{"metaConfig":{"objective":"conversions","pixelId":"1234567890","attributionSetting":{"clickThroughDays":1,"engagedViewDays":1}}}`,
				want: "engagedViewDays 1 needs viewThroughDays 1"},
			{name: "a string setting", config: `{"metaConfig":{"objective":"conversions","pixelId":"1234567890","attributionSetting":"7d_click"}}`,
				want: `invalid campaign config: metaConfig: "attributionSetting" must be an object of clickThroughDays, viewThroughDays and engagedViewDays (integers)`},
		})
	})
}
