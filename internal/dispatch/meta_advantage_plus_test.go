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

const advantagePlusSettings = `"advantagePlus":true,"objective":"conversions","pixelId":"123456","budget":40,"campaignBudget":true,"advantagePlacements":true`

func setAdvantagePlusFlags(t *testing.T) {
	t.Helper()
	for _, env := range []string{
		constants.EnvMetaAdvantagePlusEnabled, constants.EnvMetaCampaignBudgetEnabled, constants.EnvMetaAdvantagePlacementsEnabled,
		constants.EnvMetaAudienceTargetingEnabled, constants.EnvMetaAdSetsEnabled, constants.EnvMetaSpecialAdCategoriesEnabled,
	} {
		t.Setenv(env, "true")
	}
}

func TestMeta_PreflightCreate_AdvantagePlus(t *testing.T) {
	setAdvantagePlusFlags(t)
	const audience = `,"targeting":{"advantageAudience":true}`
	good := `{"metaConfig":{` + advantagePlusSettings + audience + `}}`
	for _, v := range []string{"", "TRUE", "1"} {
		t.Setenv(constants.EnvMetaAdvantagePlusEnabled, v)
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "false", config: `{"metaConfig":{"advantagePlus":false,"budget":5}}`},
			{name: "sent", config: good, want: `metaConfig.advantagePlus is disabled on this deployment (META_ADVANTAGE_PLUS_ENABLED is not "true")`},
		})
	}
	t.Setenv(constants.EnvMetaAdvantagePlusEnabled, "true")
	without := func(old, repl string) string { return strings.Replace(good, old, repl, 1) }
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "one ad set", config: good},
		{name: "several ad sets", config: `{"metaConfig":{` + advantagePlusSettings + `,"adSets":[{"name":"US","geoTargets":["US"],"targeting":{"advantageAudience":true}},{"name":"UK","geoTargets":["GB"]}]}}`},
		{name: "several ad sets, no audience", config: `{"metaConfig":{` + advantagePlusSettings + `,"adSets":` + twoAdSetsNoBudget + `}}`, want: "needs targeting.advantageAudience true"},
		{name: "not a boolean", config: without(`"advantagePlus":true`, `"advantagePlus":"true"`), want: `"advantagePlus" must be a boolean`},
		{name: "objective", config: without(`"conversions"`, `"traffic"`), want: "needs the conversions or leads objective"},
		{name: "no campaign budget", config: without(`"campaignBudget":true`, `"campaignBudget":false`), want: "needs campaignBudget true"},
		{name: "no automatic placements", config: without(`"advantagePlacements":true`, `"advantagePlacements":false`), want: "needs advantagePlacements true"},
		{name: "no audience", config: without(audience, ``), want: "needs targeting.advantageAudience true"},
		{name: "special ad category", config: without(audience, `,"specialAdCategories":["HOUSING"]`), want: "cannot be combined with specialAdCategories"},
	})
}

// Dispatch passes the field on, records the state and the request, and applies the gate itself.
func TestMeta_Dispatch_AdvantagePlus(t *testing.T) {
	setAdvantagePlusFlags(t)
	config := json.RawMessage(`{"metaConfig":{` + advantagePlusSettings + `,"targeting":{"advantageAudience":true},"geoTargets":["US"],"startDate":"2099-01-01","endDate":"2099-02-01","variants":[{"primaryText":"Join us","headline":"KubeCon"}]}}`)
	a := newAdSetEditAPI(t, map[string]metaAddAnswer{
		"POST act_777/campaigns": {body: `{"id":"555"}`}, "POST act_777/adsets": {body: `{"id":"901"}`},
		"POST act_777/adcreatives": {body: `{"id":"300"}`}, "POST act_777/ads": {body: `{"id":"400"}`},
		"settings 555": {body: `{"id":"555","advantage_state_info":{"advantage_state":"ADVANTAGE_PLUS_SALES"}}`},
	})
	c, err := a.d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, config)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(c.Result), `"AdvantageState":"ADVANTAGE_PLUS_SALES"`) || !strings.Contains(string(c.ConfigSnapshot), `"advantagePlus":true`) {
		t.Errorf("result %s, snapshot %s", c.Result, c.ConfigSnapshot)
	}
	t.Setenv(constants.EnvMetaAdvantagePlusEnabled, "")
	before := len(a.writes())
	if c, err := a.d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, config); c != nil || !errors.Is(err, domain.ErrCreateConfigInvalid) || len(a.writes()) != before {
		t.Errorf("flag off: %v, %v", c, err)
	}
}
