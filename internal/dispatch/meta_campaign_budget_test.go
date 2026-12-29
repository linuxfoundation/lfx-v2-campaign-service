// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const twoAdSetsNoBudget = `[{"name":"US","geoTargets":["US"]},{"name":"UK","geoTargets":["GB"]}]`

func TestMeta_PreflightCreate_CampaignBudget(t *testing.T) {
	for _, env := range []string{constants.EnvMetaAdSetsEnabled, constants.EnvMetaSpendCapEnabled, constants.EnvMetaFrequencyCapEnabled, constants.EnvMetaAdScheduleEnabled, constants.EnvMetaCostCapEnabled} {
		t.Setenv(env, "true")
	}
	with := func(rest string) string { return `{"metaConfig":{"campaignBudget":true` + rest + `}}` }
	for _, v := range []string{"", "TRUE", "1"} {
		t.Setenv(constants.EnvMetaCampaignBudgetEnabled, v)
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "false", config: `{"metaConfig":{"campaignBudget":false,"budget":5}}`},
			{name: "sent", config: with(`,"budget":5`), want: `metaConfig.campaignBudget is disabled on this deployment (META_CAMPAIGN_BUDGET_ENABLED is not "true")`},
		})
	}
	t.Setenv(constants.EnvMetaCampaignBudgetEnabled, "true")
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "one ad set", config: with(`,"budget":5`)},
		{name: "several ad sets", config: with(`,"budget":5,"adSets":` + twoAdSetsNoBudget)},
		{name: "entries with null and zero budgets", config: with(`,"budget":5,"adSets":[{"name":"a","budget":null},{"name":"b","budget":0}]`)},
		{name: "not a boolean", config: `{"metaConfig":{"campaignBudget":"true","budget":5}}`, want: `"campaignBudget" must be a boolean`},
		{name: "no budget", config: with(``), want: "metaConfig.campaignBudget: needs budget"},
		{name: "mistyped budget", config: with(`,"budget":"5"`), want: "metaConfig.campaignBudget: needs budget"},
		{name: "a budget per ad set", config: with(`,"budget":5,"adSets":` + twoAdSets), want: "metaConfig.adSets entry 1: budget: cannot be combined with campaignBudget"},
		{name: "campaign geo beside ad sets", config: with(`,"budget":5,"geoTargets":["US"],"adSets":` + twoAdSetsNoBudget), want: "metaConfig.geoTargets: cannot be combined with adSets"},
		{name: "spend cap", config: with(`,"budget":5,"spendCap":200`), want: "cannot be combined with spendCap"},
		{name: "frequency cap", config: with(`,"budget":5,"objective":"awareness","frequencyCap":{"maxImpressions":2,"intervalDays":7}`), want: "cannot be combined with frequencyCap"},
		{name: "ad schedule", config: with(`,"budget":5,"lifetimeBudget":true,"adSchedule":{"days":[1],"startMinute":60,"endMinute":120}`), want: "cannot be combined with adSchedule"},
		{name: "cost cap at the budget", config: with(`,"budget":5,"costCap":5,"adSets":` + twoAdSetsNoBudget), want: "costCap: 5 is not below the budget 5"},
	})
}

// Dispatch records the campaign's one budget, not a sum, and applies the gate itself.
func TestMeta_Dispatch_CampaignBudget(t *testing.T) {
	t.Setenv(constants.EnvMetaAdSetsEnabled, "true")
	t.Setenv(constants.EnvMetaCampaignBudgetEnabled, "true")
	config := json.RawMessage(`{"metaConfig":{"campaignBudget":true,"budget":40,"startDate":"2099-01-01","endDate":"2099-02-01","variants":[{"primaryText":"Join us","headline":"KubeCon"}],"adSets":` + twoAdSetsNoBudget + `}}`)
	a := newAdSetEditAPI(t, map[string]metaAddAnswer{
		"POST act_777/campaigns": {body: `{"id":"555"}`}, "POST act_777/adsets": {body: `{"id":"901"}`},
		"POST act_777/adcreatives": {body: `{"id":"300"}`}, "POST act_777/ads": {body: `{"id":"400"}`},
	})
	c, err := a.d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, config)
	if err != nil {
		t.Fatal(err)
	}
	if c.BudgetAmount == nil || *c.BudgetAmount != 40 || !metaBudgetOnCampaign(c) || !metaSeveralAdSets(c) {
		t.Errorf("budget %v, result %s", c.BudgetAmount, c.Result)
	}
	if !strings.Contains(string(c.ConfigSnapshot), `"campaignBudget":true`) {
		t.Errorf("snapshot = %s", c.ConfigSnapshot)
	}
	t.Setenv(constants.EnvMetaCampaignBudgetEnabled, "")
	before := len(a.writes())
	if c, err := a.d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, config); c != nil || !errors.Is(err, domain.ErrCreateConfigInvalid) || len(a.writes()) != before {
		t.Errorf("flag off: %v, %v", c, err)
	}
}

func campaignBudgetRow() *model.Campaign {
	row := adSetEditRow()
	row.Result = []byte(strings.Replace(string(row.Result), `{`, `{"CampaignBudget":true,`, 1))
	return row
}

func TestMeta_WriteBudget_OnCampaign(t *testing.T) {
	campaign := func(rest string) map[string]metaAddAnswer {
		return map[string]metaAddAnswer{"settings 555": {body: `{"id":"555","account_id":"777",` + rest + `}`}}
	}
	const auto = `"bid_strategy":"LOWEST_COST_WITHOUT_CAP"`
	daily := campaign(`"daily_budget":"1000","lifetime_budget":"0",` + auto)
	// The ad sets of such a campaign report no strategy of their own.
	capped := func(strategy, bid903 string) map[string]metaAddAnswer {
		out := campaign(`"daily_budget":"1000","bid_strategy":"` + strategy + `"`)
		for id, amount := range map[string]string{"901": "100", "902": "100", "903": bid903} {
			out["bid "+id] = metaAddAnswer{body: `{"id":"` + id + `","campaign_id":"555","billing_event":"LINK_CLICKS","optimization_goal":"LINK_CLICKS","bid_amount":` + amount + `}`}
		}
		return out
	}
	// The ad set with the highest bid is gone, so its bid no longer counts.
	gone := func(status string) map[string]metaAddAnswer {
		out := capped("COST_CAP", "9999")
		out["bid 903"] = metaAddAnswer{body: strings.Replace(out["bid 903"].body, `{`, `{"status":"`+status+`",`, 1)}
		return out
	}
	for name, tc := range map[string]struct {
		answers map[string]metaAddAnswer
		change  model.BudgetChange
		write   string
		is      error
		want    string
	}{
		"daily":                    {answers: daily, write: `/555 {"daily_budget":"2500"}`},
		"lifetime":                 {answers: campaign(`"lifetime_budget":"9000",` + auto), change: model.BudgetChange{Type: model.BudgetLifetime}, write: `/555 {"lifetime_budget":"2500"}`},
		"above every cost cap":     {answers: capped("COST_CAP", "2499"), write: `/555 {"daily_budget":"2500"}`},
		"at one ad set's cost cap": {answers: capped("COST_CAP", "2500"), is: domain.ErrBudgetAmountRejected, want: "cost cap of 25.00"},
		"over a deleted one's":     {answers: gone("DELETED"), write: `/555 {"daily_budget":"2500"}`},
		"over an archived one's":   {answers: gone("ARCHIVED"), write: `/555 {"daily_budget":"2500"}`},
		"under a paused one's":     {answers: gone("PAUSED"), is: domain.ErrBudgetAmountRejected},
		"five times the bid cap":   {answers: capped("LOWEST_COST_WITH_BID_CAP", "500"), write: `/555 {"daily_budget":"2500"}`},
		"under five times it":      {answers: capped("LOWEST_COST_WITH_BID_CAP", "501"), is: domain.ErrBudgetAmountRejected, want: "at least 5 times"},
		"an ad set is named":       {answers: daily, change: model.BudgetChange{AdSetID: "902"}, is: domain.ErrMetaBudgetOnCampaign},
		"other pacing":             {answers: daily, change: model.BudgetChange{Type: model.BudgetLifetime}, is: domain.ErrBudgetUnwritable},
		"moved to ad set budgets":  {answers: campaign(auto), is: domain.ErrBudgetUnwritable, want: "holds no budget of its own"},
		"two budgets":              {answers: campaign(`"daily_budget":"1","lifetime_budget":"2",` + auto), is: domain.ErrBudgetUnwritable},
		"unreadable budget":        {answers: campaign(`"daily_budget":"10.5",` + auto), is: domain.ErrBudgetUnwritable},
		"no strategy":              {answers: campaign(`"daily_budget":"1000"`), is: domain.ErrBudgetUnwritable, want: "no bid strategy"},
		"another account":          {answers: map[string]metaAddAnswer{"settings 555": {body: `{"id":"555","account_id":"778","daily_budget":"1000",` + auto + `}`}}, is: domain.ErrCampaignAccountMismatch},
		"no account":               {answers: map[string]metaAddAnswer{"settings 555": {body: `{"id":"555","daily_budget":"1000",` + auto + `}`}}, is: domain.ErrCampaignAccountMismatch},
		"another campaign":         {answers: map[string]metaAddAnswer{"settings 555": {body: `{"id":"556","account_id":"777","daily_budget":"1000",` + auto + `}`}}, want: "does not describe that campaign"},
		"finer than a cent":        {answers: daily, change: model.BudgetChange{Amount: 25.001}, is: domain.ErrBudgetAmountRejected},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAdSetEditAPI(t, tc.answers)
			change := tc.change
			if change.Amount == 0 {
				change.Amount = 25
			}
			if change.Type == "" {
				change.Type = model.BudgetDaily
			}
			err := a.d.WriteBudget(context.Background(), "proj", model.ProviderMetaAds, campaignBudgetRow(), change)
			if tc.write != "" {
				if err != nil || !slices.Equal(a.writes(), []string{tc.write}) {
					t.Errorf("err = %v, writes %v", err, a.writes())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || (tc.is != nil && !errors.Is(err, tc.is)) || len(a.writes()) != 0 {
				t.Errorf("err = %v, writes %v", err, a.writes())
			}
		})
	}
}

// The strategy and the budget a bid is checked against are the campaign's; the bid stays on the ad set.
func TestMeta_WriteBid_BudgetOnCampaign(t *testing.T) {
	const bidCap, clicks = `"bid_strategy":"LOWEST_COST_WITH_BID_CAP"`, `{"id":"901","campaign_id":"555","billing_event":"LINK_CLICKS","optimization_goal":"LINK_CLICKS","bid_amount":100`
	const write = `/901 {"bid_amount":235}`
	for name, tc := range map[string]struct {
		campaign, adSet string
		write           string
		is              error
	}{
		"five times the bid":      {campaign: `"account_id":"777","daily_budget":"1175",` + bidCap, write: write},
		"under five times it":     {campaign: `"account_id":"777","daily_budget":"1174",` + bidCap, is: domain.ErrBidAmountRejected},
		"lifetime":                {campaign: `"account_id":"777","lifetime_budget":"300",` + bidCap, write: write},
		"automatic bidding":       {campaign: `"account_id":"777","daily_budget":"9000","bid_strategy":"LOWEST_COST_WITHOUT_CAP"`, is: domain.ErrBidUnwritable},
		"no strategy":             {campaign: `"account_id":"777","daily_budget":"9000"`, adSet: `,` + bidCap, is: domain.ErrBidUnwritable},
		"unreadable budget":       {campaign: `"account_id":"777","daily_budget":"10.5",` + bidCap, is: domain.ErrBidUnwritable},
		"another account":         {campaign: `"account_id":"778","daily_budget":"9000",` + bidCap, is: domain.ErrCampaignAccountMismatch},
		"moved to ad set budgets": {campaign: `"account_id":"777"`, adSet: `,` + bidCap, write: write},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAdSetEditAPI(t, map[string]metaAddAnswer{
				"settings 555": {body: `{"id":"555",` + tc.campaign + `}`}, "bid 901": {body: clicks + tc.adSet + `}`},
			})
			row := &model.Campaign{PlatformCampaignID: "555", Result: []byte(`{"AccountID":"act_777","CampaignID":"555","CampaignBudget":true,"AdSetID":"901"}`)}
			err := a.d.WriteBid(context.Background(), "proj", model.ProviderMetaAds, row, model.BidChange{Amount: 2.35, Type: model.BidTypeCPC})
			if tc.write != "" {
				if err != nil || !slices.Equal(a.writes(), []string{tc.write}) {
					t.Errorf("err = %v, writes %v", err, a.writes())
				}
				return
			}
			if !errors.Is(err, tc.is) || len(a.writes()) != 0 {
				t.Errorf("err = %v, writes %v", err, a.writes())
			}
		})
	}
}

// Only a definite refusal of the write says the campaign was not changed.
func TestMeta_WriteBudget_OnCampaign_ClassifiesTheWrite(t *testing.T) {
	for status, unconfirmed := range map[int]bool{http.StatusBadRequest: false, http.StatusInternalServerError: true} {
		a := newAdSetEditAPI(t, map[string]metaAddAnswer{
			"settings 555": {body: `{"id":"555","account_id":"777","daily_budget":"1000","bid_strategy":"LOWEST_COST_WITHOUT_CAP"}`},
			"POST 555":     {status: status, body: `{"error":{"message":"no","code":100}}`},
		})
		err := a.d.WriteBudget(context.Background(), "proj", model.ProviderMetaAds, campaignBudgetRow(), model.BudgetChange{Amount: 25, Type: model.BudgetDaily})
		var u interface{ Unconfirmed() bool }
		if err == nil || errors.As(err, &u) != unconfirmed {
			t.Errorf("status %d: %v", status, err)
		}
	}
}

// The readback compares the campaign's own budget only for a campaign created with one.
func TestMeta_ReadSettings_CampaignBudget(t *testing.T) {
	body := func(budget string) settingsRoute {
		return settingsRoute{status: 200, body: `{"id":"555","name":"n","status":"PAUSED","account_id":"777",` + budget + `,"bid_strategy":"COST_CAP"}`}
	}
	adSet := settingsRoute{status: 200, body: `{"id":"888","campaign_id":"555","start_time":"2026-08-01T00:00:00+0000"}`}
	for name, tc := range map[string]struct {
		result, budget string
		want           map[string]fieldWant // nil is an error
	}{
		"one ad set": {`"CampaignBudget":true,"AdSetID":"888"`, `"daily_budget":"5000","lifetime_budget":"0"`, map[string]fieldWant{
			settingsFieldBudgetAmount: {"50.00", "50.00", model.SettingsMatch}, settingsFieldBudgetType: {"daily", "daily", model.SettingsMatch},
			settingsFieldBiddingStrategy: {"", "COST_CAP", model.SettingsUnknown}}},
		"several ad sets, changed upstream": {`"CampaignBudget":true,"AdSets":[{"AdSetID":"888"},{"AdSetID":"889"}]`, `"lifetime_budget":"7000"`, map[string]fieldWant{
			settingsFieldBudgetAmount: {"50.00", "70.00", model.SettingsDiverged}, settingsFieldBudgetType: {"daily", "lifetime", model.SettingsDiverged}}},
		"moved to ad set budgets": {`"CampaignBudget":true,"AdSetID":"888"`, `"daily_budget":"0"`, map[string]fieldWant{
			settingsFieldBudgetAmount: {"50.00", "", model.SettingsUnknown}}},
		"unreadable": {`"CampaignBudget":true,"AdSetID":"888"`, `"daily_budget":5000`, nil},
		"created with an ad set budget": {`"AdSetID":"888"`, `"daily_budget":5000`, map[string]fieldWant{
			settingsFieldBudgetAmount: {"50.00", "", model.SettingsUnknown}, settingsFieldBiddingStrategy: {"", "", model.SettingsUnknown}}},
	} {
		t.Run(name, func(t *testing.T) {
			routes := metaSettingsRoutes()
			routes[metaSettingsCampaignPath], routes[metaSettingsAdSetPath] = body(tc.budget), adSet
			d, _ := metaSettingsDispatcher(t, routes)
			row := metaSettingsRow()
			row.Result = json.RawMessage(`{"AccountID":"act_777","CampaignID":"555",` + tc.result + `}`)
			rb, err := d.ReadSettings(context.Background(), "proj", model.ProviderMetaAds, row)
			if tc.want == nil {
				if err == nil {
					t.Error("an unreadable budget was reported as a readback")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for field, w := range tc.want {
				f := settingsField(t, rb, field)
				if derefOr(f.Recorded) != w.recorded || derefOr(f.Upstream) != w.upstream || f.Comparison != w.verdict {
					t.Errorf("%s = (%q, %q, %s), want %+v", field, derefOr(f.Recorded), derefOr(f.Upstream), f.Comparison, w)
				}
			}
		})
	}
}
