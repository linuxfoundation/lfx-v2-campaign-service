// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// TestMeta_PreflightCreate_NarrowFlags: narrowing needs its own flag and, for each list in a group,
// the flag of the top-level list of that name; no audience flag.
func TestMeta_PreflightCreate_NarrowFlags(t *testing.T) {
	const interests = `{"metaConfig":{"targeting":{"interests":["1"],"narrow":[{"interests":["2"]}]}}}`
	const behaviors = `{"metaConfig":{"targeting":{"interests":["1"],"narrow":[{"behaviors":["2"]}]}}}`
	t.Setenv(constants.EnvMetaAudienceTargetingEnabled, "false")
	t.Setenv(constants.EnvMetaInterestTargetingEnabled, "true")
	t.Setenv(constants.EnvMetaBehaviorTargetingEnabled, "false")
	t.Run("off", func(t *testing.T) {
		t.Setenv(constants.EnvMetaNarrowTargetingEnabled, "1")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "narrow", config: interests, want: `metaConfig.targeting.narrow is disabled on this deployment (META_NARROW_TARGETING_ENABLED is not "true")`},
		})
	})
	t.Run("on", func(t *testing.T) {
		t.Setenv(constants.EnvMetaNarrowTargetingEnabled, "true")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "interests", config: interests},
			{name: "behaviors, flag off", config: behaviors, want: "META_BEHAVIOR_TARGETING_ENABLED"},
			{name: "nothing to narrow", config: `{"metaConfig":{"targeting":{"narrow":[{"interests":["2"]}]}}}`, want: "narrow needs at least one entry"},
			{name: "not a list", config: `{"metaConfig":{"targeting":{"interests":["1"],"narrow":{"interests":["2"]}}}}`, want: "narrow (a list of objects of interests"},
		})
	})
}
