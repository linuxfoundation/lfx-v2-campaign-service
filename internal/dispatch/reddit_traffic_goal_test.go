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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const trafficObjective = `,"objective":"traffic"`

func TestRedditTrafficGoal_PreflightRefusesWhileTheDeploymentGateIsOff(t *testing.T) {
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, flag := range []string{"", "TRUE"} { // a typo fails closed
		t.Setenv(constants.EnvRedditTrafficGoalEnabled, flag)
		for goal, want := range map[string]string{
			"CLICKS":             constants.EnvRedditTrafficGoalEnabled, // spelling the default is still setting the field
			"LANDING_PAGE_VISIT": "is refused by Reddit",                // the flag would not help (#1175)
		} {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(trafficObjective+`,"trafficGoal":"`+goal+`"`))
			requireConversionEventRefusal(t, err, want)
		}
	}
	err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(trafficObjective))
	if !errors.Is(err, domain.ErrPreflightNotApplicable) {
		t.Fatalf("absent with the gate off: want admitted, got %v", err)
	}
}

func TestRedditTrafficGoal_PreflightRules(t *testing.T) {
	t.Setenv(constants.EnvRedditTrafficGoalEnabled, "true")
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct{ name, extra, want string }{
		{"null", trafficObjective + `,"trafficGoal":null`, "redditConfig.trafficGoal: must be a string"},
		{"not a string", trafficObjective + `,"trafficGoal":1`, "redditConfig.trafficGoal: must be a string"},
		{"empty", trafficObjective + `,"trafficGoal":" "`, "redditConfig.trafficGoal: an empty value is refused"},
		{"unknown value", trafficObjective + `,"trafficGoal":"PAGE_VISIT"`, "is not one of CLICKS"},
		{"landing-page visits", trafficObjective + `,"trafficGoal":"landing_page_visit"`, "LANDING_PAGE_VISIT is refused by Reddit"}, // #1175
		{"landing-page visits, ad-group budgets", trafficObjective + `,"adGroupBudgets":{"adGroup":50},"trafficGoal":"LANDING_PAGE_VISIT"`, "LANDING_PAGE_VISIT is refused by Reddit"},
		{"case-variant key", trafficObjective + `,"TrafficGoal":"CLICKS"`, `use "trafficGoal" (exact spelling)`},
		{"default objective", `,"trafficGoal":"CLICKS"`, "takes its own goal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(tc.extra))
			requireConversionEventRefusal(t, err, tc.want)
		})
	}
	err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(trafficObjective+`,"trafficGoal":"clicks"`))
	if !errors.Is(err, domain.ErrPreflightNotApplicable) {
		t.Fatalf("with the gate on: want admitted, got %v", err)
	}
}

func TestRedditTrafficGoal_DispatchSendsTheGoal(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra, want string }{
		{"omitted keeps CLICKS", "", commentsImage + trafficObjective, "CLICKS"},
		{"spelled out", "true", commentsImage + trafficObjective + `,"trafficGoal":"clicks"`, "CLICKS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditTrafficGoalEnabled, tc.flag)
			a := &attributionAPI{}
			if _, err := a.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, conversionEventCfg(tc.extra)); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if got := a.campaign["optimization_goal"]; got != tc.want {
				t.Fatalf("campaign optimization_goal = %v, want %s", got, tc.want)
			}
			if len(a.adGroups) == 0 {
				t.Fatal("no ad group was created")
			}
			for _, ag := range a.adGroups {
				if got := ag["optimization_goal"]; got != tc.want {
					t.Fatalf("ad group optimization_goal = %v, want %s", got, tc.want)
				}
			}
		})
	}
}

func TestRedditTrafficGoal_DispatchRefusesBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra, want string }{
		{"gate off", "", commentsImage + trafficObjective + `,"trafficGoal":"CLICKS"`, constants.EnvRedditTrafficGoalEnabled},
		{"landing-page visits", "true", commentsImage + trafficObjective + `,"trafficGoal":"LANDING_PAGE_VISIT"`, "LANDING_PAGE_VISIT is refused by Reddit"}, // #1175
		{"mistyped", "true", commentsImage + trafficObjective + `,"trafficGoal":7`, "redditConfig.trafficGoal: must be a string"},
		{"awareness objective", "true", commentsImage + `,"objective":"awareness","trafficGoal":"CLICKS"`, "takes its own goal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditTrafficGoalEnabled, tc.flag)
			a := &attributionAPI{}
			camp, err := a.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, conversionEventCfg(tc.extra))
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

func TestRedditTrafficGoal_ConfigSnapshotReplays(t *testing.T) {
	for _, tc := range []struct{ flag, extra string }{{"", trafficObjective}, {"true", trafficObjective + `,"trafficGoal":"CLICKS"`}} {
		t.Setenv(constants.EnvRedditTrafficGoalEnabled, tc.flag)
		var cfg redditConfig
		mustDecode(t, conversionEventCfg(tc.extra), "redditConfig", &cfg)
		snapshot := campaignFromReddit(context.Background(), &reddit.CampaignResult{}, cfg).ConfigSnapshot
		if tc.flag == "" && strings.Contains(string(snapshot), `"trafficGoal"`) {
			t.Fatalf("snapshot %s records an omitted trafficGoal", snapshot)
		}
		replay := json.RawMessage(`{"redditConfig":` + string(snapshot) + `}`)
		var again redditConfig
		mustDecode(t, replay, "redditConfig", &again)
		if err := checkRedditTrafficGoal(replay, again); err != nil {
			t.Fatalf("snapshot %s does not replay: %v", snapshot, err)
		}
		if again.TrafficGoal != cfg.TrafficGoal {
			t.Fatalf("replayed %q, want %q", again.TrafficGoal, cfg.TrafficGoal)
		}
	}
}
