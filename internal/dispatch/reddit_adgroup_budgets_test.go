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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// adGroupBudgetsCfg is a $400, 30-day create with subreddits; keywords make it a split create.
func adGroupBudgetsCfg(extra string) json.RawMessage {
	return json.RawMessage(`{"redditConfig":{"budgetUsd":400,"startDate":"2099-08-01","endDate":"2099-08-31","subreddits":["kubernetes"]` + extra + `}}`)
}

const (
	splitBudgets  = `,"keywords":["k8s"],"adGroupBudgets":{"communities":250,"keywords":150}`
	singleBudgets = `,"adGroupBudgets":{"adGroup":400}`
)

// Each field is refused while its own flag is off (a typo fails closed); absent never is.
func TestRedditAdGroupBudgets_PreflightRefusesWhileTheGatesAreOff(t *testing.T) {
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, flag := range []string{"", "TRUE"} {
		t.Setenv(constants.EnvRedditAdGroupBudgetsEnabled, flag)
		t.Setenv(constants.EnvRedditSpendCapEnabled, flag)
		for extra, want := range map[string]string{
			singleBudgets:     constants.EnvRedditAdGroupBudgetsEnabled,
			`,"spendCap":500`: constants.EnvRedditSpendCapEnabled,
		} {
			requireConversionEventRefusal(t, d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, adGroupBudgetsCfg(extra)), want)
		}
	}
	// A refusal that suggests a field this deployment refuses names that field's flag.
	requireConversionEventRefusal(t, d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds,
		adGroupBudgetsCfg(`,"objective":"traffic","bidding":{"strategy":"manual","bidAmount":0.5}`)), constants.EnvRedditAdGroupBudgetsEnabled)
	t.Setenv(constants.EnvRedditSpendCapEnabled, "true")
	for _, env := range []string{constants.EnvRedditAdGroupBudgetsEnabled, constants.EnvRedditDailyBudgetEnabled} {
		requireConversionEventRefusal(t, d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, adGroupBudgetsCfg(`,"spendCap":500`)), env)
	}
	if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, adGroupBudgetsCfg(``)); !errors.Is(err, domain.ErrPreflightNotApplicable) {
		t.Fatalf("absent with the gates off: want admitted, got %v", err)
	}
}

func TestRedditAdGroupBudgets_PreflightRules(t *testing.T) {
	t.Setenv(constants.EnvRedditAdGroupBudgetsEnabled, "true")
	t.Setenv(constants.EnvRedditSpendCapEnabled, "true")
	t.Setenv(constants.EnvRedditAttributionWindowEnabled, "true")
	t.Setenv(constants.EnvRedditBidStrategiesEnabled, "true")
	t.Setenv(constants.EnvRedditDailyBudgetEnabled, "true")
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct{ name, extra, want string }{
		{"null", `,"adGroupBudgets":null`, "redditConfig.adGroupBudgets: must be an object"},
		{"empty object", `,"adGroupBudgets":{}`, "redditConfig.adGroupBudgets: must be an object"},
		{"unknown key", `,"adGroupBudgets":{"single":400}`, `"single" is not one of them`},
		{"case-variant inner key", `,"adGroupBudgets":{"AdGroup":400}`, `"AdGroup" is not one of them`},
		{"string amount", `,"adGroupBudgets":{"adGroup":"400"}`, "or not a number"},
		{"case-variant key", `,"AdGroupBudgets":{"adGroup":400}`, `use "adGroupBudgets" (exact spelling)`},
		{"split keys on one ad group", `,"adGroupBudgets":{"communities":200,"keywords":200}`, `set only "adGroup"`},
		{"one key on a split create", `,"keywords":["k8s"],"adGroupBudgets":{"adGroup":400}`, "makes two"},
		{"zero stray key on one ad group", `,"adGroupBudgets":{"adGroup":400,"communities":0}`, `"communities" is for a create with both subreddits and keywords`},
		{"zero stray key on a split create", `,"keywords":["k8s"],"adGroupBudgets":{"communities":250,"keywords":150,"adGroup":0}`, `"adGroup" is for a create with one ad group`},
		{"total differs", `,"adGroupBudgets":{"adGroup":300}`, "budgetUsd 400 must equal the total of adGroupBudgets, 300"},
		{"an ad group under the floor", `,"keywords":["k8s"],"adGroupBudgets":{"communities":350,"keywords":50}`, "adGroupBudgets.keywords: lifetime budget $50.00"},
		{"attribution window", `,"attributionWindow":"SEVEN_DAY_CLICKS"` + singleBudgets, "attributionWindow needs campaign budget optimization"},
		{"schedule", `,"schedule":[{"startDay":1,"startHour":9,"endDay":1,"endHour":17}]` + singleBudgets, "schedule (dayparting)"},
		{"cost cap", `,"objective":"traffic","bidding":{"strategy":"costCap","bidAmount":2}` + singleBudgets, "target cost or cost cap"},
		{"spend cap null", `,"spendCap":null`, "redditConfig.spendCap: must be a number"},
		{"spend cap string", `,"spendCap":"500"`, "redditConfig.spendCap: must be a number"},
		{"spend cap zero", `,"spendCap":0`, "spendCap must be a finite number greater than zero"},
		{"spend cap on a lifetime campaign budget", `,"spendCap":750`, `redditConfig.spendCap: spendCap needs budgetType "daily" or adGroupBudgets`},
		{"spend cap sub-micro", `,"spendCap":1.0000001`, "not a whole number of micro-units"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "schedule" {
				t.Setenv(constants.EnvRedditGenderLanguageDaypartingEnabled, "true")
			}
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, adGroupBudgetsCfg(tc.extra))
			requireConversionEventRefusal(t, err, tc.want)
		})
	}
	for _, extra := range []string{splitBudgets, singleBudgets, `,"budgetType":"daily","spendCap":750.25`, splitBudgets + `,"spendCap":400`,
		`,"objective":"traffic","bidding":{"strategy":"manual","bidAmount":0.5}` + singleBudgets} {
		if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, adGroupBudgetsCfg(extra)); !errors.Is(err, domain.ErrPreflightNotApplicable) {
			t.Fatalf("%s with the gates on: want admitted, got %v", extra, err)
		}
	}
}

// Dispatch hands the budgets and the cap to the client: CBO off, no campaign budget, each ad
// group its own goal_value, and the campaign's spend_cap.
func TestRedditAdGroupBudgets_DispatchSendsThem(t *testing.T) {
	t.Setenv(constants.EnvRedditAdGroupBudgetsEnabled, "true")
	t.Setenv(constants.EnvRedditSpendCapEnabled, "true")
	a := &attributionAPI{}
	if _, err := a.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, adGroupBudgetsCfg(commentsImage+splitBudgets+`,"spendCap":450`)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.campaign["is_campaign_budget_optimization"] != false || a.campaign["goal_value"] != nil || a.campaign["spend_cap"] != float64(450_000_000) {
		t.Fatalf("campaign = %v, want CBO off, no goal_value, spend_cap 450000000", a.campaign)
	}
	if len(a.adGroups) != 2 || a.adGroups[0]["goal_value"] != float64(250_000_000) || a.adGroups[1]["goal_value"] != float64(150_000_000) {
		t.Fatalf("ad groups = %v, want goal_value 250000000 then 150000000", a.adGroups)
	}
}

// Dispatch re-checks for any path that skipped PreflightCreate, before any upstream request.
func TestRedditAdGroupBudgets_DispatchRefusesBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra, want string }{
		{"budgets gate off", "", commentsImage + singleBudgets, constants.EnvRedditAdGroupBudgetsEnabled},
		{"spend cap gate off", "", commentsImage + `,"spendCap":500`, constants.EnvRedditSpendCapEnabled},
		// A wrong type fails the config decode too; the field-specific refusal must win.
		{"mistyped budgets", "true", commentsImage + `,"adGroupBudgets":[400]`, "redditConfig.adGroupBudgets: must be an object"},
		{"mistyped spend cap", "true", commentsImage + `,"spendCap":"500"`, "redditConfig.spendCap: must be a number"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditAdGroupBudgetsEnabled, tc.flag)
			t.Setenv(constants.EnvRedditSpendCapEnabled, tc.flag)
			a := &attributionAPI{}
			camp, err := a.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, adGroupBudgetsCfg(tc.extra))
			if camp != nil {
				t.Fatalf("no campaign may be returned, got %+v", camp)
			}
			requirePreCreate(t, err)
			requireConversionEventRefusal(t, err, tc.want)
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.requests != 0 {
				t.Fatalf("%d Reddit requests were sent before the refusal", a.requests)
			}
		})
	}
}

// A stored config_snapshot replays: omitted choices stay absent, set ones replay unchanged.
func TestRedditAdGroupBudgets_ConfigSnapshotReplays(t *testing.T) {
	t.Setenv(constants.EnvRedditAdGroupBudgetsEnabled, "true")
	t.Setenv(constants.EnvRedditSpendCapEnabled, "true")
	for _, extra := range []string{``, splitBudgets + `,"spendCap":450`} {
		var cfg redditConfig
		mustDecode(t, adGroupBudgetsCfg(extra), "redditConfig", &cfg)
		snapshot := campaignFromReddit(context.Background(), &reddit.CampaignResult{}, cfg).ConfigSnapshot
		if extra == `` && (strings.Contains(string(snapshot), `"adGroupBudgets"`) || strings.Contains(string(snapshot), `"spendCap"`)) {
			t.Fatalf("snapshot %s records an omitted choice", snapshot)
		}
		replay := json.RawMessage(`{"redditConfig":` + string(snapshot) + `}`)
		var again redditConfig
		mustDecode(t, replay, "redditConfig", &again)
		if err := checkRedditAdGroupBudgets(replay, again, time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil {
			t.Fatalf("snapshot %s does not replay: %v", snapshot, err)
		}
		if err := checkRedditSpendCap(replay, again); err != nil {
			t.Fatalf("snapshot %s does not replay: %v", snapshot, err)
		}
	}
}
