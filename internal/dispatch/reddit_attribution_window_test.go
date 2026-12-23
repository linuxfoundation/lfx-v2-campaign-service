// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

func TestRedditAttributionWindow_PreflightRefusesWhileTheDeploymentGateIsOff(t *testing.T) {
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, flag := range []string{"", "TRUE"} { // a typo fails closed
		t.Setenv(constants.EnvRedditAttributionWindowEnabled, flag)
		// Spelling the default is still setting the field: the gate never reads the value.
		for _, extra := range []string{`,"attributionWindow":"SEVEN_DAY_CLICKS"`, `,"attributionWindow":"SEVEN_DAY_CLICKS_ONE_DAY_VIEW"`} {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(extra))
			requireConversionEventRefusal(t, err, constants.EnvRedditAttributionWindowEnabled)
		}
	}
	// Absent is never refused, whatever the gate.
	err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(``))
	if !errors.Is(err, domain.ErrPreflightNotApplicable) {
		t.Fatalf("absent with the gate off: want admitted, got %v", err)
	}
}

func TestRedditAttributionWindow_PreflightRules(t *testing.T) {
	t.Setenv(constants.EnvRedditAttributionWindowEnabled, "true")
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct{ name, extra, want string }{
		{"null", `,"attributionWindow":null`, "redditConfig.attributionWindow: must be a string"},
		{"not a string", `,"attributionWindow":7`, "redditConfig.attributionWindow: must be a string"},
		{"empty", `,"attributionWindow":" "`, "redditConfig.attributionWindow: an empty value is refused"},
		{"unknown value", `,"attributionWindow":"ONE_DAY_VIEW"`, "is not one of SEVEN_DAY_CLICKS_ONE_DAY_VIEW, SEVEN_DAY_CLICKS"},
		{"case-variant key", `,"AttributionWindow":"SEVEN_DAY_CLICKS"`, `use "attributionWindow" (exact spelling)`},
		{"traffic objective", `,"objective":"traffic","attributionWindow":"SEVEN_DAY_CLICKS"`, "applies only to objective"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(tc.extra))
			requireConversionEventRefusal(t, err, tc.want)
		})
	}
	for _, extra := range []string{
		`,"attributionWindow":"seven_day_clicks"`, // case-insensitive value
		`,"objective":"conversions","attributionWindow":"SEVEN_DAY_CLICKS_ONE_DAY_VIEW"`,
	} {
		err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(extra))
		if !errors.Is(err, domain.ErrPreflightNotApplicable) {
			t.Fatalf("%s with the gate on: want admitted, got %v", extra, err)
		}
	}
}

// attributionAPI is a Reddit API stand-in recording the campaign and ad-group create bodies.
type attributionAPI struct {
	mu       sync.Mutex
	requests int
	campaign map[string]any
	adGroups []map[string]any
}

func (a *attributionAPI) dispatcher(t *testing.T) *RedditDispatcher {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.requests++
		var body struct {
			Data map[string]any `json:"data"`
		}
		if r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
		}
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/posts"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "t3_new"}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/campaigns"):
			a.campaign = body.Data
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "cmp_1"}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ad_groups"):
			a.adGroups = append(a.adGroups, body.Data)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "ag_1"}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ads"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "ad_1"}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{}})
		}
	}))
	t.Cleanup(api.Close)
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	t.Cleanup(tok.Close)
	return NewRedditDispatcher(
		fakeConnReader{conn: activeRedditConn(goodRedditCreds)}, identityEncryptor{},
		reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL(tok.URL),
		reddit.WithNowFunc(func() time.Time { return time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC) }),
	)
}

// The choice goes on the campaign only: under campaign budget optimization the ad groups inherit it,
// and an ad group that sent its own would have to match.
func TestRedditAttributionWindow_DispatchSendsTheChoiceOnTheCampaign(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra, want string }{
		{"omitted keeps the default", "", commentsImage, "SEVEN_DAY_CLICKS_ONE_DAY_VIEW"},
		{"clicks only", "true", commentsImage + `,"attributionWindow":"seven_day_clicks"`, "SEVEN_DAY_CLICKS"},
		{"clicks and views", "true", commentsImage + `,"attributionWindow":"SEVEN_DAY_CLICKS_ONE_DAY_VIEW"`, "SEVEN_DAY_CLICKS_ONE_DAY_VIEW"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditAttributionWindowEnabled, tc.flag)
			a := &attributionAPI{}
			if _, err := a.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, conversionEventCfg(tc.extra)); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if got := a.campaign["view_through_conversion_type"]; got != tc.want {
				t.Fatalf("campaign view_through_conversion_type = %v, want %s", got, tc.want)
			}
			if len(a.adGroups) == 0 {
				t.Fatal("no ad group was created")
			}
			for _, ag := range a.adGroups {
				if v, ok := ag["view_through_conversion_type"]; ok {
					t.Fatalf("ad group sent its own view_through_conversion_type %v; it must inherit the campaign's", v)
				}
			}
		})
	}
}

// Dispatch re-checks for any path that skipped PreflightCreate, before any upstream request.
func TestRedditAttributionWindow_DispatchRefusesBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra, want string }{
		{"gate off", "", commentsImage + `,"attributionWindow":"SEVEN_DAY_CLICKS"`, constants.EnvRedditAttributionWindowEnabled},
		// A wrong type fails the config decode too; the field-specific refusal must win.
		{"mistyped", "true", commentsImage + `,"attributionWindow":7`, "redditConfig.attributionWindow: must be a string"},
		{"awareness objective", "true", commentsImage + `,"objective":"awareness","attributionWindow":"SEVEN_DAY_CLICKS"`, "applies only to objective"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditAttributionWindowEnabled, tc.flag)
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

// A stored config_snapshot replays: an omitted choice stays absent, so the snapshot of a default
// create passes the gate when it is off, and a set one replays to the same value.
func TestRedditAttributionWindow_ConfigSnapshotReplays(t *testing.T) {
	for _, tc := range []struct{ flag, extra string }{{"", ``}, {"true", `,"attributionWindow":"SEVEN_DAY_CLICKS"`}} {
		t.Setenv(constants.EnvRedditAttributionWindowEnabled, tc.flag)
		var cfg redditConfig
		mustDecode(t, conversionEventCfg(tc.extra), "redditConfig", &cfg)
		snapshot := campaignFromReddit(context.Background(), &reddit.CampaignResult{}, cfg).ConfigSnapshot
		if tc.extra == `` && strings.Contains(string(snapshot), `"attributionWindow"`) {
			t.Fatalf("snapshot %s records an omitted attributionWindow", snapshot)
		}
		replay := json.RawMessage(`{"redditConfig":` + string(snapshot) + `}`)
		var again redditConfig
		mustDecode(t, replay, "redditConfig", &again)
		if err := checkRedditAttributionWindow(replay, again); err != nil {
			t.Fatalf("snapshot %s does not replay: %v", snapshot, err)
		}
		if again.AttributionWindow != cfg.AttributionWindow {
			t.Fatalf("replayed %q, want %q", again.AttributionWindow, cfg.AttributionWindow)
		}
	}
}
