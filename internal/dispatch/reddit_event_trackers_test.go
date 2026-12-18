// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const trackersOK = `,"eventTrackers":[{"type":"CLICK","url":"https://ad.doubleclick.net/c?acct=SECRET"},{"type":"view","url":"https://pixel.example/v"}]`

func TestRedditEventTrackers_PreflightRefusesWhileTheDeploymentGateIsOff(t *testing.T) {
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, flag := range []string{"", "TRUE"} {
		t.Setenv(constants.EnvRedditEventTrackersEnabled, flag)
		err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(trackersOK))
		requireConversionEventRefusal(t, err, constants.EnvRedditEventTrackersEnabled)
		err = d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(``))
		if !errors.Is(err, domain.ErrPreflightNotApplicable) {
			t.Fatalf("absent with the gate %q: want admitted, got %v", flag, err)
		}
	}
}

func TestRedditEventTrackers_PreflightRules(t *testing.T) {
	t.Setenv(constants.EnvRedditEventTrackersEnabled, "true")
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct{ name, extra, want string }{
		{"null", `,"eventTrackers":null`, "redditConfig.eventTrackers: must be an array"},
		{"not an array", `,"eventTrackers":"https://t.example"`, "redditConfig.eventTrackers: must be an array"},
		{"empty", `,"eventTrackers":[]`, "redditConfig.eventTrackers: an empty list is refused"},
		{"case-variant key", `,"EventTrackers":[{"type":"CLICK","url":"https://t.example"}]`, `use "eventTrackers" (exact spelling)`},
		{"an unknown type", `,"eventTrackers":[{"type":"OPEN","url":"https://t.example"}]`, "type must be CLICK or VIEW"},
		{"http", `,"eventTrackers":[{"type":"CLICK","url":"http://t.example"}]`, "url must be an absolute https URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(tc.extra))
			requireConversionEventRefusal(t, err, tc.want)
		})
	}
	err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(trackersOK))
	if !errors.Is(err, domain.ErrPreflightNotApplicable) {
		t.Fatalf("trackers with the gate on: want admitted, got %v", err)
	}
}

func TestRedditEventTrackers_DispatchSendsThem(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra, want string }{
		{"omitted sends none", "", commentsImage, ""},
		{"set", "true", commentsImage + trackersOK, `[{"type":"CLICK","url":"https://ad.doubleclick.net/c?acct=SECRET"},{"type":"VIEW","url":"https://pixel.example/v"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditEventTrackersEnabled, tc.flag)
			a := &commentsAPI{}
			if _, err := a.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, conversionEventCfg(tc.extra)); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			got, has := a.ad["event_trackers"]
			if tc.want == "" {
				if has {
					t.Fatalf("event_trackers %v sent with none chosen", got)
				}
				return
			}
			raw, _ := json.Marshal(got)
			if string(raw) != tc.want {
				t.Fatalf("event_trackers = %s, want %s", raw, tc.want)
			}
		})
	}
}

func TestRedditEventTrackers_DispatchRefusesBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra, want string }{
		{"gate off", "", commentsImage + trackersOK, constants.EnvRedditEventTrackersEnabled},
		{"mistyped", "true", commentsImage + `,"eventTrackers":7`, "redditConfig.eventTrackers: must be an array"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditEventTrackersEnabled, tc.flag)
			a := &commentsAPI{}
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

// The stored snapshot keeps each tracker's type and only its URL's scheme and host (the rest carries the
// provider's account parameters), and replays through the checks.
func TestRedditEventTrackers_ConfigSnapshotRedactsAndReplays(t *testing.T) {
	t.Setenv(constants.EnvRedditEventTrackersEnabled, "true")
	var cfg redditConfig
	mustDecode(t, conversionEventCfg(trackersOK), "redditConfig", &cfg)
	snapshot := campaignFromReddit(context.Background(), &reddit.CampaignResult{}, cfg).ConfigSnapshot
	if strings.Contains(string(snapshot), "SECRET") {
		t.Fatalf("snapshot %s keeps a tracker's query", snapshot)
	}
	var stored redditConfig
	if err := json.Unmarshal(snapshot, &stored); err != nil {
		t.Fatalf("snapshot %s: %v", snapshot, err)
	}
	if want := []reddit.EventTracker{{Type: "CLICK", URL: "https://ad.doubleclick.net"}, {Type: "view", URL: "https://pixel.example"}}; !reflect.DeepEqual(stored.EventTrackers, want) {
		t.Fatalf("stored trackers = %+v, want %+v (scheme and host only)", stored.EventTrackers, want)
	}
	replay := json.RawMessage(`{"redditConfig":` + string(snapshot) + `}`)
	if err := checkRedditEventTrackers(replay); err != nil {
		t.Fatalf("snapshot %s does not replay: %v", snapshot, err)
	}
	if err := checkRedditEventTrackers(conversionEventCfg(``)); err != nil {
		t.Fatalf("an omitted list: %v", err)
	}
}
